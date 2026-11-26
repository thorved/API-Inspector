ALTER TABLE traffic_logs ADD COLUMN captured_at_utc TEXT GENERATED ALWAYS AS (
    substr(created_at, 1, 19) || '.' ||
    substr(
        CASE WHEN substr(created_at, 20, 1) = '.'
             THEN substr(created_at, 21, length(created_at) - 21)
             ELSE '' END || '000000000',
        1, 9
    ) || 'Z'
) VIRTUAL;

CREATE INDEX idx_traffic_logs_captured_at_utc ON traffic_logs(captured_at_utc);
CREATE INDEX idx_traffic_logs_project_captured_at_utc ON traffic_logs(project_id, captured_at_utc);

CREATE TABLE traffic_capture_order (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    capture_id TEXT NOT NULL UNIQUE REFERENCES traffic_logs(id) ON DELETE CASCADE
);

INSERT INTO traffic_capture_order (capture_id)
SELECT id FROM traffic_logs ORDER BY rowid;

CREATE TRIGGER track_traffic_capture_order AFTER INSERT ON traffic_logs
BEGIN
    INSERT INTO traffic_capture_order (capture_id) VALUES (NEW.id);
END;
