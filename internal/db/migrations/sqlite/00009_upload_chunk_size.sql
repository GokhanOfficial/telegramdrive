-- +goose Up
ALTER TABLE upload_sessions ADD COLUMN chunk_bytes BIGINT;
-- +goose Down
ALTER TABLE upload_sessions DROP COLUMN chunk_bytes;
