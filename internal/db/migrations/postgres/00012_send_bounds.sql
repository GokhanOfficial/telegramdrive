-- +goose Up
ALTER TABLE upload_parts ADD COLUMN send_floor BIGINT;
-- +goose Down
ALTER TABLE upload_parts DROP COLUMN send_floor;
