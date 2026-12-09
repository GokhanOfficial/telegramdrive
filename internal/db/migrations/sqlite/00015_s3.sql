-- +goose Up
CREATE TABLE s3_credentials (
    id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    label TEXT NOT NULL,
    secret_enc BLOB NOT NULL,
    created_at TIMESTAMP NOT NULL
);
CREATE INDEX s3_credentials_user_idx ON s3_credentials (user_id);
ALTER TABLE nodes ADD COLUMN s3_etag TEXT;
ALTER TABLE upload_sessions ADD COLUMN s3_etag TEXT;

CREATE INDEX nodes_s3_list_idx ON nodes
    (user_id, COALESCE(parent_id, 0), (name || CASE WHEN kind = 'dir' THEN '/' ELSE '' END) COLLATE BINARY)
    WHERE trashed_at IS NULL;

-- +goose Down
DROP INDEX nodes_s3_list_idx;
ALTER TABLE upload_sessions DROP COLUMN s3_etag;
ALTER TABLE nodes DROP COLUMN s3_etag;
DROP TABLE s3_credentials;
