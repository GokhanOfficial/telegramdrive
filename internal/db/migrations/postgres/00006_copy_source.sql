-- +goose Up
ALTER TABLE upload_sessions ADD COLUMN copy_source_id BIGINT;
CREATE INDEX upload_sessions_copy_source ON upload_sessions (copy_source_id);
-- +goose Down
DROP INDEX upload_sessions_copy_source;
ALTER TABLE upload_sessions DROP COLUMN copy_source_id;
