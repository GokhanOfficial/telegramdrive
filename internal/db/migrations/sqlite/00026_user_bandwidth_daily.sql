-- +goose Up
CREATE TABLE user_bandwidth_daily (
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    day TEXT NOT NULL,
    uploaded_bytes BIGINT NOT NULL CHECK (uploaded_bytes >= 0),
    downloaded_bytes BIGINT NOT NULL CHECK (downloaded_bytes >= 0),
    upload_count BIGINT NOT NULL CHECK (upload_count >= 0),
    download_count BIGINT NOT NULL CHECK (download_count >= 0),
    PRIMARY KEY (user_id, day)
);

-- +goose Down
DROP TABLE user_bandwidth_daily;
