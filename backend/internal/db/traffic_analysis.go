package db

import (
	"context"
	"encoding/json"
	"fmt"
)

type TrafficWindowMetrics struct {
	RequestCount    int      `json:"requestCount"`
	ErrorCount      int      `json:"errorCount"`
	ErrorRate       *float64 `json:"errorRate"`
	MedianLatencyMS *float64 `json:"medianLatencyMs"`
	P95LatencyMS    *int64   `json:"p95LatencyMs"`
	FailureIDs      []string `json:"failureIds"`
}

type TrafficRouteMetrics struct {
	Method     string                `json:"method"`
	Path       string                `json:"path"`
	Primary    TrafficWindowMetrics  `json:"primary"`
	Comparison *TrafficWindowMetrics `json:"comparison,omitempty"`
}

type TrafficAnalysis struct {
	Routes        []TrafficRouteMetrics `json:"routes"`
	OmittedRoutes int                   `json:"omittedRoutes"`
}

func (store *Store) AnalyzeTraffic(ctx context.Context, projectSlug string, primary TrafficTimeWindow, comparison *TrafficTimeWindow) (TrafficAnalysis, error) {
	windows := "(0, ?, ?)"
	args := []any{primary.From.UTC().Format(trafficTimeFormat), primary.To.UTC().Format(trafficTimeFormat)}
	if comparison != nil {
		windows += ", (1, ?, ?)"
		args = append(args, comparison.From.UTC().Format(trafficTimeFormat), comparison.To.UTC().Format(trafficTimeFormat))
	}
	where, whereArgs := trafficProjectCondition(projectSlug)
	args = append(args, whereArgs...)
	query := fmt.Sprintf(`
		WITH windows(label, lo, hi) AS (VALUES %s),
		samples AS (
			SELECT w.label, l.method, l.path, l.duration_ms, l.id, o.seq, %s AS failed
			FROM windows w
			JOIN traffic_logs l ON l.captured_at_utc >= w.lo AND l.captured_at_utc < w.hi
			JOIN projects p ON p.id = l.project_id
			JOIN traffic_capture_order o ON o.capture_id = l.id
			WHERE %s
		),
		ranked AS (
			SELECT *,
				COUNT(*) OVER (PARTITION BY label, method, path) AS sample_count,
				ROW_NUMBER() OVER (PARTITION BY label, method, path ORDER BY duration_ms, seq) AS latency_rank,
				ROW_NUMBER() OVER (PARTITION BY label, method, path, failed ORDER BY seq DESC) AS failure_rank
			FROM samples
		),
		metrics AS (
			SELECT label, method, path,
				COUNT(*) AS requests, SUM(failed) AS errors,
				AVG(CASE WHEN latency_rank IN ((sample_count + 1) / 2, (sample_count + 2) / 2)
					THEN duration_ms END) AS median,
				MAX(CASE WHEN latency_rank = (95 * sample_count + 99) / 100 THEN duration_ms END) AS p95,
				json_group_array(id ORDER BY seq DESC) FILTER (WHERE failed AND failure_rank <= 3) AS failures
			FROM ranked GROUP BY label, method, path
		),
		routes AS (
			SELECT method, path,
				MAX(CASE WHEN label = 0 THEN requests ELSE 0 END) AS primary_count,
				MAX(CASE WHEN label = 1 THEN requests ELSE 0 END) AS comparison_count
			FROM metrics GROUP BY method, path
		),
		selected AS (
			SELECT *, COUNT(*) OVER () AS total
			FROM routes
			ORDER BY primary_count DESC, comparison_count DESC, method, path
			LIMIT 50
		)
		SELECT r.method, r.path, r.total,
			r.primary_count, COALESCE(a.errors, 0), a.median, a.p95, COALESCE(a.failures, '[]'),
			r.comparison_count, COALESCE(b.errors, 0), b.median, b.p95, COALESCE(b.failures, '[]')
		FROM selected r
		LEFT JOIN metrics a ON a.label = 0 AND a.method = r.method AND a.path = r.path
		LEFT JOIN metrics b ON b.label = 1 AND b.method = r.method AND b.path = r.path
		ORDER BY r.primary_count DESC, r.comparison_count DESC, r.method, r.path
	`, windows, failedTraffic, where)
	rows, err := store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return TrafficAnalysis{}, err
	}
	defer rows.Close()

	result := TrafficAnalysis{Routes: make([]TrafficRouteMetrics, 0)}
	var count int
	for rows.Next() {
		var route TrafficRouteMetrics
		var previous TrafficWindowMetrics
		var primaryIDs, comparisonIDs []byte
		if err := rows.Scan(&route.Method, &route.Path, &count,
			&route.Primary.RequestCount, &route.Primary.ErrorCount, &route.Primary.MedianLatencyMS, &route.Primary.P95LatencyMS, &primaryIDs,
			&previous.RequestCount, &previous.ErrorCount, &previous.MedianLatencyMS, &previous.P95LatencyMS, &comparisonIDs,
		); err != nil {
			return TrafficAnalysis{}, err
		}
		if err := route.Primary.setDerivedMetrics(primaryIDs); err != nil {
			return TrafficAnalysis{}, err
		}
		if comparison != nil {
			if err := previous.setDerivedMetrics(comparisonIDs); err != nil {
				return TrafficAnalysis{}, err
			}
			route.Comparison = &previous
		}
		result.Routes = append(result.Routes, route)
	}
	result.OmittedRoutes = count - len(result.Routes)
	return result, rows.Err()
}

func (metrics *TrafficWindowMetrics) setDerivedMetrics(ids []byte) error {
	if metrics.RequestCount != 0 {
		rate := float64(metrics.ErrorCount) / float64(metrics.RequestCount)
		metrics.ErrorRate = &rate
	}
	return json.Unmarshal(ids, &metrics.FailureIDs)
}
