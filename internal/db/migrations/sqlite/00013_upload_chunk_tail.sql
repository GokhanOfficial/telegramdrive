-- +goose Up
ALTER TABLE upload_parts ADD COLUMN chunk_confirmed BIGINT NOT NULL DEFAULT 0;
ALTER TABLE upload_parts ADD COLUMN chunk_tail BLOB;

-- +goose Down
ALTER TABLE upload_parts DROP COLUMN chunk_tail;
ALTER TABLE upload_parts DROP COLUMN chunk_confirmed;
