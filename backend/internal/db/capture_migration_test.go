package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"api-inspector/backend/internal/config"
	"api-inspector/backend/internal/models"
)

func TestCaptureHistoryMigrationPreservesSaveOrder(t *testing.T) {
	cfg := config.Default()
	cfg.DatabasePath = filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	initial, err := migrationFiles.ReadFile("migrations/001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ExecContext(t.Context(), string(initial)); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ExecContext(t.Context(), `
		CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL);
		INSERT INTO schema_migrations VALUES ('migrations/001_init.sql', '2026-01-01T00:00:00Z');
		INSERT INTO projects VALUES ('project', 'Project', 'project', 'http://example.test', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
		INSERT INTO traffic_logs (
			id, project_id, method, path, full_url, query_json, request_headers_json,
			request_body_preview, request_content_type, response_headers_json,
			response_body_preview, response_content_type, created_at
		) VALUES
			('z-first', 'project', 'GET', '/one', '', '{}', '{}', '', '', '{}', '', '', '2026-01-01T00:00:00Z'),
			('a-second', 'project', 'GET', '/two', '', '{}', '{}', '', '', '{}', '', '', '2026-01-01T00:00:00.1Z');
	`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(t.Context(), cfg, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, want := range []struct {
		id, timestamp string
		sequence      int64
	}{{"z-first", "2026-01-01T00:00:00.000000000Z", 1}, {"a-second", "2026-01-01T00:00:00.100000000Z", 2}} {
		sequence, err := store.CaptureSequence(t.Context(), want.id)
		if err != nil || sequence != want.sequence {
			t.Fatalf("capture %s sequence = %d, want %d (%v)", want.id, sequence, want.sequence, err)
		}
		var timestamp string
		if err := store.db.QueryRowContext(t.Context(), "SELECT captured_at_utc FROM traffic_logs WHERE id = ?", want.id).Scan(&timestamp); err != nil || timestamp != want.timestamp {
			t.Fatalf("capture %s indexed time = %q, want %q (%v)", want.id, timestamp, want.timestamp, err)
		}
	}
	if count, err := store.ClearTrafficLogs(t.Context(), "project"); err != nil || count != 2 {
		t.Fatalf("cleared %d entries: %v", count, err)
	}
	sequence, err := store.CaptureSequence(t.Context(), "")
	if err != nil || sequence != 2 {
		t.Fatalf("watermark after clear = %d (%v)", sequence, err)
	}
	record := &models.TrafficLogRecord{ID: "new", ProjectID: "project", Method: "GET", Path: "/new"}
	if err := store.InsertTrafficLog(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	match, err := store.FirstCaptureAfter(t.Context(), sequence, TrafficLogMetadataFilters{})
	if err != nil || match.ID != "new" {
		t.Fatalf("capture saved after clear = %+v (%v)", match, err)
	}
}
