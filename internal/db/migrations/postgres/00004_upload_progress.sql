-- +goose Up
ALTER TABLE upload_sessions ADD COLUMN expected_hashes BYTEA;
ALTER TABLE upload_parts ADD COLUMN plain_digests BYTEA;
ALTER TABLE upload_parts ADD COLUMN route_class INTEGER NOT NULL DEFAULT 1;
ALTER TABLE upload_parts ADD COLUMN sending BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE upload_parts DROP COLUMN sending;
ALTER TABLE upload_parts DROP COLUMN route_class;
ALTER TABLE upload_parts DROP COLUMN plain_digests;
ALTER TABLE upload_sessions DROP COLUMN expected_hashes;
