package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type CaptureSide string

const (
	RequestSide  CaptureSide = "request"
	ResponseSide CaptureSide = "response"
)

type CapturedBody struct {
	Text          []byte
	ContentType   string
	OriginalBytes int
	StoredBytes   int
	Status        int
	Binary        bool
	Truncated     bool
}

// ReadCaptureBody selects one side and only the requested byte range of its stored text.
func (store *Store) ReadCaptureBody(ctx context.Context, id string, side CaptureSide, offset, limit int) (CapturedBody, error) {
	if side != RequestSide && side != ResponseSide {
		return CapturedBody{}, errors.New("invalid capture side")
	}
	query := fmt.Sprintf(`
		SELECT %s_content_type, %s_body_size, length(CAST(%s_body_preview AS BLOB)),
			response_status, %s_body_binary = 1, %s_body_truncated = 1,
			substr(CAST(%s_body_preview AS BLOB), ?, ?)
		FROM traffic_logs WHERE id = ?
	`, side, side, side, side, side, side)
	var body CapturedBody
	err := store.db.QueryRowContext(ctx, query, offset+1, limit, id).Scan(
		&body.ContentType, &body.OriginalBytes, &body.StoredBytes,
		&body.Status, &body.Binary, &body.Truncated, &body.Text,
	)
	return body, err
}

func (store *Store) CapturedHeaders(ctx context.Context, id string, side CaptureSide) (map[string][]string, error) {
	if side != RequestSide && side != ResponseSide {
		return nil, errors.New("invalid capture side")
	}
	query := fmt.Sprintf("SELECT %s_headers_json FROM traffic_logs WHERE id = ?", side)
	var raw string
	if err := store.db.QueryRowContext(ctx, query, id).Scan(&raw); err != nil {
		return nil, err
	}
	return decodeCapturedValues(raw)
}

func decodeCapturedValues(raw string) (map[string][]string, error) {
	var values map[string][]string
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &values); err != nil {
			return nil, err
		}
	}
	if values == nil {
		values = make(map[string][]string)
	}
	return values, nil
}

func (store *Store) CaptureQueryNames(ctx context.Context, id string) ([]string, error) {
	var encoded []byte
	err := store.db.QueryRowContext(ctx, `
		SELECT (SELECT json_group_array(key) FROM json_each(NULLIF(l.query_json, '')))
		FROM traffic_logs l WHERE l.id = ?
	`, id).Scan(&encoded)
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal(encoded, &names); err != nil {
		return nil, err
	}
	return names, nil
}

func (store *Store) CaptureSequence(ctx context.Context, id string) (int64, error) {
	var sequence int64
	if id == "" {
		err := store.db.QueryRowContext(ctx, `
			SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'traffic_capture_order'), 0)
		`).Scan(&sequence)
		return sequence, err
	}
	err := store.db.QueryRowContext(ctx, "SELECT seq FROM traffic_capture_order WHERE capture_id = ?", id).Scan(&sequence)
	return sequence, err
}

func (store *Store) FirstCaptureAfter(ctx context.Context, sequence int64, filters TrafficLogMetadataFilters) (TrafficLogMetadata, error) {
	conditions, args := trafficMetadataConditions(filters)
	conditions = append(conditions, "o.seq > ?")
	query := fmt.Sprintf(`
		SELECT %s
		FROM traffic_capture_order o
		INNER JOIN traffic_logs l ON l.id = o.capture_id
		INNER JOIN projects p ON p.id = l.project_id
		WHERE %s
		ORDER BY o.seq
		LIMIT 1
	`, trafficMetadataColumns, strings.Join(conditions, " AND "))
	var capture TrafficLogMetadata
	err := scanTrafficMetadata(store.db.QueryRowContext(ctx, query, append(args, sequence)...), &capture)
	return capture, err
}
