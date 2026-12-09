-- +goose Up
ALTER TABLE channels ADD COLUMN vault_sending BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose Down
ALTER TABLE channels DROP COLUMN vault_sending;
