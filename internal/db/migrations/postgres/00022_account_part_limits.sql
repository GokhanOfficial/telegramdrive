-- +goose Up
ALTER TABLE accounts ADD COLUMN max_concurrent_parts INTEGER NOT NULL DEFAULT 2
    CHECK (max_concurrent_parts BETWEEN 1 AND 8);

-- +goose Down
ALTER TABLE accounts DROP COLUMN max_concurrent_parts;
