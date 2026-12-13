-- +goose Up
ALTER TABLE nodes ADD COLUMN name_fold TEXT NOT NULL DEFAULT '';
-- Non-unique by design: exact sibling names remain case-sensitive.
CREATE INDEX nodes_name_fold ON nodes (user_id, parent_id, name_fold) WHERE trashed_at IS NULL;

-- Go completes Unicode folding after goose commits, retrying on interrupted startup.
INSERT INTO settings (key, value_json, updated_at)
VALUES ('migration.node_name_fold', 'true', CURRENT_TIMESTAMP);

-- +goose Down
DELETE FROM settings WHERE key = 'migration.node_name_fold';
DROP INDEX nodes_name_fold;
ALTER TABLE nodes DROP COLUMN name_fold;
