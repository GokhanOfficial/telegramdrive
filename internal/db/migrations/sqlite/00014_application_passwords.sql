-- +goose Up
CREATE TABLE application_passwords (
    id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    label TEXT NOT NULL,
    secret_hash TEXT NOT NULL UNIQUE,
    created_at TIMESTAMP NOT NULL
);
CREATE INDEX application_passwords_user_idx ON application_passwords (user_id);
ALTER TABLE upload_sessions ADD COLUMN replace_node_id BIGINT;

-- +goose Down
ALTER TABLE upload_sessions DROP COLUMN replace_node_id;
DROP TABLE application_passwords;
