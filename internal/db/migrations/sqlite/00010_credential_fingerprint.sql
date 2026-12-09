-- +goose Up
ALTER TABLE accounts ADD COLUMN credential_fingerprint TEXT;
CREATE UNIQUE INDEX accounts_credential_fingerprint ON accounts (credential_fingerprint);
-- +goose Down
DROP INDEX accounts_credential_fingerprint;
ALTER TABLE accounts DROP COLUMN credential_fingerprint;
