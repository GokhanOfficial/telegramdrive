-- +goose Up
ALTER TABLE channels ADD COLUMN placement_seq BIGINT NOT NULL DEFAULT 0;
CREATE INDEX upload_parts_pending_channel ON upload_parts (channel_id)
    WHERE message_id IS NULL AND channel_id IS NOT NULL;

-- +goose Down
DROP INDEX upload_parts_pending_channel;
ALTER TABLE channels DROP COLUMN placement_seq;
