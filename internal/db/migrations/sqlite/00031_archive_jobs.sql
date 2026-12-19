-- +goose Up
CREATE TABLE archive_jobs (
    id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMP NOT NULL,
    state TEXT NOT NULL,
    result TEXT NOT NULL
);
CREATE INDEX archive_jobs_owner ON archive_jobs(user_id, created_at DESC);

-- +goose Down
DROP TABLE archive_jobs;
