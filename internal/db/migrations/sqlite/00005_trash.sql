-- +goose Up
ALTER TABLE nodes ADD COLUMN trash_root_id BIGINT;
ALTER TABLE nodes ADD COLUMN purging BOOLEAN NOT NULL DEFAULT FALSE;
CREATE INDEX nodes_trash_root ON nodes (trash_root_id);

-- +goose Down
DROP INDEX nodes_trash_root;
ALTER TABLE nodes DROP COLUMN purging;
ALTER TABLE nodes DROP COLUMN trash_root_id;
