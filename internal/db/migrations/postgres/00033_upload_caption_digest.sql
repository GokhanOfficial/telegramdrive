-- +goose Up
-- Digest of the caption metadata posted with an upload part, so finalizing a
-- single-part upload can skip the caption edit when it is already final.
ALTER TABLE upload_parts ADD COLUMN caption_digest BYTEA;

-- +goose Down
ALTER TABLE upload_parts DROP COLUMN caption_digest;
