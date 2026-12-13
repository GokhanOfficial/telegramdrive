-- +goose Up
ALTER TABLE upload_sessions ADD COLUMN purge_replaced BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE upload_sessions DROP COLUMN purge_replaced;
