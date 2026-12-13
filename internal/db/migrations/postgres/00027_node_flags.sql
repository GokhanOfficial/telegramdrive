-- +goose Up
ALTER TABLE nodes ADD COLUMN is_starred BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE nodes ADD COLUMN is_archived BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE nodes ADD COLUMN is_hidden BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX nodes_starred ON nodes (user_id, modified_at DESC, id DESC)
    WHERE is_starred = TRUE AND trashed_at IS NULL;
CREATE INDEX nodes_archived ON nodes (user_id, modified_at DESC, id DESC)
    WHERE is_archived = TRUE AND trashed_at IS NULL;
CREATE INDEX nodes_hidden ON nodes (user_id, modified_at DESC, id DESC)
    WHERE is_hidden = TRUE AND trashed_at IS NULL;

-- +goose Down
DROP INDEX nodes_hidden;
DROP INDEX nodes_archived;
DROP INDEX nodes_starred;
ALTER TABLE nodes DROP COLUMN is_hidden;
ALTER TABLE nodes DROP COLUMN is_archived;
ALTER TABLE nodes DROP COLUMN is_starred;
