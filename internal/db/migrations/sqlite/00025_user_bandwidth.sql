-- +goose Up
CREATE TABLE user_bandwidth (
    user_id BIGINT NOT NULL PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    uploaded_bytes BIGINT NOT NULL CHECK (uploaded_bytes >= 0),
    downloaded_bytes BIGINT NOT NULL CHECK (downloaded_bytes >= 0)
);

-- +goose Down
DROP TABLE user_bandwidth;
