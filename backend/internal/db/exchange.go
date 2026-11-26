package db

import (
	"context"
	"encoding/json"
	"time"

	"api-inspector/backend/internal/models"
)

type CapturedExchange struct {
	ID              string
	Project         models.TrafficProjectRef
	CreatedAt       time.Time
	DurationMS      int64
	UpstreamError   string
	Method          string
	URL             string
	Path            string
	QueryParams     map[string][]string
	RequestHeaders  map[string][]string
	ResponseHeaders map[string][]string
	UploadedFiles   []models.UploadedFile
}

func (store *Store) CaptureQueryParams(ctx context.Context, id string) (map[string][]string, error) {
	var raw string
	if err := store.db.QueryRowContext(ctx, "SELECT query_json FROM traffic_logs WHERE id = ?", id).Scan(&raw); err != nil {
		return nil, err
	}
	return decodeCapturedValues(raw)
}

// GetCaptureExchange reads exchange fields separately from the paged body text.
func (store *Store) GetCaptureExchange(ctx context.Context, id string) (CapturedExchange, error) {
	var exchange CapturedExchange
	var createdAt, query, requestHeaders, responseHeaders, files string
	row := store.db.QueryRowContext(ctx, `
		SELECT l.id, p.id, p.name, p.slug, l.created_at, l.duration_ms, l.error_message,
			l.method, l.full_url, l.path, l.query_json, l.request_headers_json,
			l.response_headers_json, l.request_files_json
		FROM traffic_logs l
		INNER JOIN projects p ON p.id = l.project_id
		WHERE l.id = ?
	`, id)
	if err := row.Scan(
		&exchange.ID, &exchange.Project.ID, &exchange.Project.Name, &exchange.Project.Slug,
		&createdAt, &exchange.DurationMS, &exchange.UpstreamError, &exchange.Method, &exchange.URL,
		&exchange.Path, &query, &requestHeaders, &responseHeaders, &files,
	); err != nil {
		return CapturedExchange{}, err
	}
	var err error
	exchange.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return CapturedExchange{}, err
	}
	exchange.QueryParams, err = decodeCapturedValues(query)
	if err != nil {
		return CapturedExchange{}, err
	}
	exchange.RequestHeaders, err = decodeCapturedValues(requestHeaders)
	if err != nil {
		return CapturedExchange{}, err
	}
	exchange.ResponseHeaders, err = decodeCapturedValues(responseHeaders)
	if err != nil {
		return CapturedExchange{}, err
	}
	if files != "" {
		if err := json.Unmarshal([]byte(files), &exchange.UploadedFiles); err != nil {
			return CapturedExchange{}, err
		}
	}
	return exchange, nil
}
