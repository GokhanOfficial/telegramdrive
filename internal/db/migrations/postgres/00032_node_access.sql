-- +goose Up
CREATE INDEX nodes_user_size ON nodes (user_id, size);
CREATE INDEX nodes_visible_dirs ON nodes (parent_id)
    WHERE kind = 'dir' AND trashed_at IS NULL AND is_hidden = FALSE;
CREATE INDEX nodes_recent ON nodes (user_id, modified_at DESC, id DESC)
    WHERE trashed_at IS NULL AND is_hidden = FALSE;
CREATE INDEX nodes_purging ON nodes (id) WHERE purging = TRUE;
CREATE INDEX nodes_children ON nodes (user_id, parent_id, id) WHERE trashed_at IS NULL;

-- +goose Down
DROP INDEX nodes_children;
DROP INDEX nodes_purging;
DROP INDEX nodes_recent;
DROP INDEX nodes_visible_dirs;
DROP INDEX nodes_user_size;
