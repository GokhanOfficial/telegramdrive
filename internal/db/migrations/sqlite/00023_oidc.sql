-- +goose Up
CREATE TABLE user_oidc_identities (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id    INTEGER   NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    issuer     TEXT      NOT NULL,
    subject    TEXT      NOT NULL,
    email      TEXT      NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    UNIQUE (issuer, subject)
);
CREATE INDEX user_oidc_identities_user_id ON user_oidc_identities (user_id);

-- +goose Down
DROP TABLE user_oidc_identities;
