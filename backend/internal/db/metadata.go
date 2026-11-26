package db

import (
	"context"
	"fmt"
	"mime"
	"strings"
	"time"
)

type ProjectMetadata struct {
	Name     string `json:"name"`
	Slug     string `json:"slug"`
	IsActive bool   `json:"isActive"`
}

type TrafficLogMetadata struct {
	ID            string    `json:"id"`
	ProjectName   string    `json:"projectName"`
	ProjectSlug   string    `json:"projectSlug"`
	Method        string    `json:"method"`
	Path          string    `json:"path"`
	Status        int       `json:"status"`
	DurationMS    int64     `json:"durationMs"`
	UpstreamError bool      `json:"upstreamError"`
	CreatedAt     time.Time `json:"createdAt"`
}

type BodyMetadata struct {
	Size      int    `json:"size"`
	MediaType string `json:"mediaType,omitempty"`
	Truncated bool   `json:"truncated"`
	Binary    bool   `json:"binary"`
}

type TrafficLogMetadataDetail struct {
	TrafficLogMetadata
	RequestBody  BodyMetadata `json:"requestBody"`
	ResponseBody BodyMetadata `json:"responseBody"`
}

type TrafficLogMetadataPage struct {
	Items      []TrafficLogMetadata `json:"items"`
	NextCursor string               `json:"nextCursor,omitempty"`
}

type TrafficLogMetadataFilters struct {
	ProjectSlug  string
	Method       string
	Status       string
	PathContains string
	Cursor       string
	Limit        int
	Window       TrafficTimeWindow
}

type TrafficTimeWindow struct {
	From *time.Time
	To   *time.Time
}

const trafficTimeFormat = "2006-01-02T15:04:05.000000000Z"

const trafficMetadataColumns = `l.id, p.name, p.slug, l.method, l.path, l.response_status,
	l.duration_ms, l.error_message != '', l.created_at`

func (store *Store) ListProjectMetadata(ctx context.Context) ([]ProjectMetadata, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT name, slug, is_active = 1 FROM projects ORDER BY name ASC, slug ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	projects := make([]ProjectMetadata, 0)
	for rows.Next() {
		var project ProjectMetadata
		if err := rows.Scan(&project.Name, &project.Slug, &project.IsActive); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

func (store *Store) ListTrafficLogMetadata(ctx context.Context, filters TrafficLogMetadataFilters) (TrafficLogMetadataPage, error) {
	limit := filters.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 50)
	conditions, args := trafficMetadataConditions(filters)
	if filters.Cursor != "" {
		conditions = append(conditions, "l.id < ?")
		args = append(args, filters.Cursor)
	}
	if filters.Window.From != nil {
		conditions = append(conditions, "l.captured_at_utc >= ?")
		args = append(args, filters.Window.From.UTC().Format(trafficTimeFormat))
	}
	if filters.Window.To != nil {
		conditions = append(conditions, "l.captured_at_utc < ?")
		args = append(args, filters.Window.To.UTC().Format(trafficTimeFormat))
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM traffic_logs l
		INNER JOIN projects p ON p.id = l.project_id
		WHERE %s
		ORDER BY l.id DESC
		LIMIT ?
	`, trafficMetadataColumns, strings.Join(conditions, " AND "))
	rows, err := store.db.QueryContext(ctx, query, append(args, limit+1)...)
	if err != nil {
		return TrafficLogMetadataPage{}, err
	}
	defer rows.Close()

	page := TrafficLogMetadataPage{Items: make([]TrafficLogMetadata, 0, limit)}
	for rows.Next() {
		if len(page.Items) == limit {
			page.NextCursor = page.Items[limit-1].ID
			break
		}
		var log TrafficLogMetadata
		if err := scanTrafficMetadata(rows, &log); err != nil {
			return TrafficLogMetadataPage{}, err
		}
		page.Items = append(page.Items, log)
	}
	return page, rows.Err()
}

func trafficMetadataConditions(filters TrafficLogMetadataFilters) ([]string, []any) {
	conditions := []string{"1 = 1"}
	var args []any
	if filters.ProjectSlug != "" {
		conditions = append(conditions, "p.slug = ?")
		args = append(args, filters.ProjectSlug)
	}
	if filters.Method != "" {
		conditions = append(conditions, "l.method = ?")
		args = append(args, strings.ToUpper(filters.Method))
	}
	if condition, statusArgs := trafficStatusFilter(filters.Status); condition != "" {
		conditions = append(conditions, condition)
		args = append(args, statusArgs...)
	}
	if filters.PathContains != "" {
		conditions = append(conditions, "INSTR(LOWER(l.path), LOWER(?)) > 0")
		args = append(args, filters.PathContains)
	}
	return conditions, args
}

func (store *Store) GetTrafficLogMetadata(ctx context.Context, id string) (TrafficLogMetadataDetail, error) {
	row := store.db.QueryRowContext(ctx, `
		SELECT `+trafficMetadataColumns+`,
			l.request_body_size, l.request_content_type, l.request_body_truncated = 1, l.request_body_binary = 1,
			l.response_body_size, l.response_content_type, l.response_body_truncated = 1, l.response_body_binary = 1
		FROM traffic_logs l
		INNER JOIN projects p ON p.id = l.project_id
		WHERE l.id = ?
	`, id)
	var log TrafficLogMetadataDetail
	var requestContentType, responseContentType string
	err := scanTrafficMetadata(row, &log.TrafficLogMetadata,
		&log.RequestBody.Size, &requestContentType, &log.RequestBody.Truncated, &log.RequestBody.Binary,
		&log.ResponseBody.Size, &responseContentType, &log.ResponseBody.Truncated, &log.ResponseBody.Binary,
	)
	if err != nil {
		return TrafficLogMetadataDetail{}, err
	}
	log.RequestBody.MediaType = mediaTypeOnly(requestContentType)
	log.ResponseBody.MediaType = mediaTypeOnly(responseContentType)
	return log, nil
}

func scanTrafficMetadata(scanner interface{ Scan(...any) error }, log *TrafficLogMetadata, extra ...any) error {
	var createdAt string
	fields := []any{&log.ID, &log.ProjectName, &log.ProjectSlug, &log.Method, &log.Path,
		&log.Status, &log.DurationMS, &log.UpstreamError, &createdAt}
	if err := scanner.Scan(append(fields, extra...)...); err != nil {
		return err
	}
	var err error
	log.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	return err
}

func mediaTypeOnly(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.Contains(mediaType, "/") {
		return ""
	}
	return mediaType
}
