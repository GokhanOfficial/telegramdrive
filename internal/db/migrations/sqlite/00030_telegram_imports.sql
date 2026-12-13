-- +goose Up
CREATE TABLE import_sessions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    mode TEXT NOT NULL CHECK (mode IN ('bot', 'account')),
    account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    target_parent_id BIGINT REFERENCES nodes(id) ON DELETE SET NULL,
    -- Distinguish an explicitly selected root from a deleted destination.
    target_is_root BOOLEAN NOT NULL DEFAULT TRUE,
    encrypt BOOLEAN NOT NULL DEFAULT FALSE,
    source_chat_id BIGINT,
    source_chat_title TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('listening','queued','running','completed','expired','cancelled','failed')),
    expires_at TIMESTAMP,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL
);
CREATE INDEX import_sessions_user_created ON import_sessions(user_id, created_at DESC);
CREATE INDEX import_sessions_listening ON import_sessions(expires_at) WHERE state = 'listening';

CREATE TABLE import_items (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id BIGINT NOT NULL REFERENCES import_sessions(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_chat_id BIGINT NOT NULL,
    source_access_hash BIGINT NOT NULL DEFAULT 0,
    source_message_id BIGINT NOT NULL,
    filename TEXT NOT NULL,
    mime TEXT NOT NULL DEFAULT '',
    size BIGINT NOT NULL DEFAULT 0,
    state TEXT NOT NULL CHECK (state IN ('queued','running','completed','failed','skipped')),
    node_id BIGINT REFERENCES nodes(id) ON DELETE SET NULL,
    error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    UNIQUE (session_id, source_chat_id, source_message_id)
);
CREATE INDEX import_items_session_id ON import_items(session_id, id);

-- +goose Down
DROP TABLE import_items;
DROP TABLE import_sessions;
