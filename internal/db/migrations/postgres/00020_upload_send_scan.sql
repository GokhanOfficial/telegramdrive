-- +goose Up
ALTER TABLE upload_parts ADD COLUMN send_scan_next BIGINT;

-- +goose Down
ALTER TABLE upload_parts DROP COLUMN send_scan_next;
