-- +goose Up
-- UTC Unix microseconds, including in scalar expressions on SQLite.
CREATE TABLE folder_stats (
    node_id INTEGER PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
    total_bytes BIGINT NOT NULL,
    computed_at BIGINT NOT NULL,
    frozen BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE TABLE folder_size_runs (
    user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    computed_at BIGINT NOT NULL
);

-- +goose Down
DROP TABLE folder_size_runs;
DROP TABLE folder_stats;
