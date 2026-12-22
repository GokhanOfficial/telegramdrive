-- Ory Kratos owns credentials and browser sessions. A user is tied to an
-- identity by kratos_id and nothing else: every other table keeps pointing at
-- users.id, so linking an account never touches its data.
-- user_oidc_identities stays as the read-only source for matching accounts
-- created by the former OIDC sign-in.

-- +goose Up
ALTER TABLE users ADD COLUMN kratos_id TEXT;
CREATE UNIQUE INDEX users_kratos_id ON users (kratos_id);
ALTER TABLE users ADD COLUMN last_seen_at TIMESTAMP;
UPDATE users SET last_seen_at = (SELECT MAX(s.last_seen) FROM sessions s WHERE s.user_id = users.id);
DROP TABLE sessions;
ALTER TABLE users DROP COLUMN password_hash;
ALTER TABLE users DROP COLUMN totp_secret_enc;
ALTER TABLE users DROP COLUMN totp_last_step;

-- +goose Down
ALTER TABLE users ADD COLUMN totp_last_step BIGINT;
ALTER TABLE users ADD COLUMN totp_secret_enc BYTEA;
ALTER TABLE users ADD COLUMN password_hash TEXT NOT NULL DEFAULT '';
CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    BIGINT    NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at TIMESTAMP NOT NULL,
    expires_at TIMESTAMP NOT NULL,
    last_seen  TIMESTAMP NOT NULL,
    user_agent TEXT      NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user_id ON sessions (user_id);
CREATE INDEX sessions_expires_at ON sessions (expires_at);
ALTER TABLE users DROP COLUMN last_seen_at;
DROP INDEX users_kratos_id;
ALTER TABLE users DROP COLUMN kratos_id;
