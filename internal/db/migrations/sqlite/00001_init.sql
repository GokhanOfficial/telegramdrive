-- Initial schema (SQLite). Keep semantically identical to
-- ../postgres/00001_init.sql.
--
-- Conventions:
--   * Timestamps are TIMESTAMP columns; the driver stores them as UTC text
--     ("2006-01-02 15:04:05.999999999+00:00") and parses them back into
--     time.Time. The application always supplies them (no SQL defaults), so
--     every stored value has the same format and compares in time order.
--   * Booleans are BOOLEAN (0/1), byte strings are BLOB.
--   * AUTOINCREMENT keeps ids from being reused, matching PostgreSQL identity.

-- +goose Up
CREATE TABLE users (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    username        TEXT      NOT NULL UNIQUE,
    password_hash   TEXT      NOT NULL,
    role            TEXT      NOT NULL DEFAULT 'user' CHECK (role IN ('admin', 'user')),
    locale          TEXT      NOT NULL DEFAULT 'en',
    quota_bytes     BIGINT,
    totp_secret_enc BLOB,
    created_at      TIMESTAMP NOT NULL,
    disabled_at     TIMESTAMP
);

CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    INTEGER   NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at TIMESTAMP NOT NULL,
    expires_at TIMESTAMP NOT NULL,
    last_seen  TIMESTAMP NOT NULL,
    user_agent TEXT      NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user_id ON sessions (user_id);
CREATE INDEX sessions_expires_at ON sessions (expires_at);

CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value_json TEXT      NOT NULL,
    updated_at TIMESTAMP NOT NULL
);

CREATE TABLE accounts (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    kind              TEXT      NOT NULL CHECK (kind IN ('bot', 'user')),
    label             TEXT      NOT NULL DEFAULT '',
    session_enc       BLOB,
    is_premium        BOOLEAN   NOT NULL DEFAULT FALSE,
    enabled           BOOLEAN   NOT NULL DEFAULT TRUE,
    daily_quota_bytes BIGINT,
    rps               REAL,
    paused_until      TIMESTAMP,
    last_error        TEXT,
    created_at        TIMESTAMP NOT NULL
);

-- day is 'YYYY-MM-DD' (UTC) text in both dialects.
CREATE TABLE account_usage (
    account_id     INTEGER NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    day            TEXT    NOT NULL,
    bytes_uploaded BIGINT  NOT NULL DEFAULT 0,
    requests       BIGINT  NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id, day)
);

CREATE TABLE channels (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    telegram_id        BIGINT    NOT NULL UNIQUE,
    title              TEXT      NOT NULL DEFAULT '',
    owner_user_id      INTEGER   REFERENCES users (id) ON DELETE SET NULL,
    message_count      BIGINT    NOT NULL DEFAULT 0,
    max_message_id     BIGINT    NOT NULL DEFAULT 0,
    active             BOOLEAN   NOT NULL DEFAULT TRUE,
    is_vault_published BOOLEAN   NOT NULL DEFAULT FALSE,
    vault_message_id   BIGINT,
    created_at         TIMESTAMP NOT NULL
);

CREATE TABLE account_channels (
    account_id  INTEGER NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    channel_id  INTEGER NOT NULL REFERENCES channels (id) ON DELETE CASCADE,
    access_hash BIGINT  NOT NULL DEFAULT 0,
    is_admin    BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (account_id, channel_id)
);
CREATE INDEX account_channels_channel_id ON account_channels (channel_id);

-- parent_id IS NULL marks a node in the user's root. Deleting a node with
-- children is refused (purge bottom-up), and so is deleting a node that
-- still has file_parts: they are the only record of messages sent to
-- Telegram, so a purge deletes the messages and then the parts first. Users
-- are disabled, not deleted, while they own nodes.
--
-- enc_header is the file's crypto header (also stored at the start of part
-- 1), kept so a ranged read needs no extra Telegram round trip.
CREATE TABLE nodes (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    uid          TEXT      NOT NULL UNIQUE
                 CHECK (length(uid) = 32 AND uid NOT GLOB '*[^0-9a-f]*'),
    user_id      INTEGER   NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    parent_id    INTEGER   REFERENCES nodes (id),
    name         TEXT      NOT NULL CHECK (name <> ''),
    kind         TEXT      NOT NULL CHECK (kind IN ('dir', 'file')),
    size         BIGINT    NOT NULL DEFAULT 0,
    mime         TEXT,
    content_hash TEXT,
    encrypted    BOOLEAN   NOT NULL DEFAULT FALSE,
    enc_header   BLOB,
    created_at   TIMESTAMP NOT NULL,
    modified_at  TIMESTAMP NOT NULL,
    trashed_at   TIMESTAMP,
    caption_rev  BIGINT    NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX nodes_sibling_name
    ON nodes (user_id, parent_id, name) WHERE trashed_at IS NULL;
CREATE UNIQUE INDEX nodes_root_name
    ON nodes (user_id, name) WHERE parent_id IS NULL AND trashed_at IS NULL;
CREATE INDEX nodes_parent_id ON nodes (parent_id);
CREATE INDEX nodes_trashed ON nodes (user_id, trashed_at) WHERE trashed_at IS NOT NULL;
CREATE INDEX nodes_content_hash ON nodes (content_hash) WHERE content_hash IS NOT NULL;

CREATE TABLE file_parts (
    node_id             INTEGER NOT NULL REFERENCES nodes (id) ON DELETE RESTRICT,
    part_no             INTEGER NOT NULL,
    channel_id          INTEGER NOT NULL REFERENCES channels (id),
    message_id          BIGINT  NOT NULL,
    account_id          INTEGER REFERENCES accounts (id) ON DELETE SET NULL,
    plain_offset        BIGINT  NOT NULL,
    plain_size          BIGINT  NOT NULL,
    stored_size         BIGINT  NOT NULL,
    part_hash           TEXT    NOT NULL,
    caption_rev_applied BIGINT  NOT NULL DEFAULT 0,
    PRIMARY KEY (node_id, part_no)
);
CREATE UNIQUE INDEX file_parts_message ON file_parts (channel_id, message_id);

-- enc_header is the new file's crypto header, kept so encryption can resume
-- after a restart; mtime is the client's modification time (caption mt).
-- Removing the target folder keeps the session (parent_id becomes NULL).
CREATE TABLE upload_sessions (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    uid          TEXT      NOT NULL UNIQUE
                 CHECK (length(uid) = 32 AND uid NOT GLOB '*[^0-9a-f]*'),
    user_id      INTEGER   NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    parent_id    INTEGER   REFERENCES nodes (id) ON DELETE SET NULL,
    name         TEXT      NOT NULL,
    size         BIGINT    NOT NULL,
    mime         TEXT,
    content_hash TEXT,
    encrypted    BOOLEAN   NOT NULL DEFAULT FALSE,
    enc_header   BLOB,
    mtime        TIMESTAMP,
    state        TEXT      NOT NULL,
    lease_owner  TEXT,
    lease_until  TIMESTAMP,
    created_at   TIMESTAMP NOT NULL,
    updated_at   TIMESTAMP NOT NULL,
    expires_at   TIMESTAMP NOT NULL
);
CREATE INDEX upload_sessions_user_id ON upload_sessions (user_id);
CREATE INDEX upload_sessions_expires_at ON upload_sessions (expires_at);

-- tg_file_id is the client-chosen MTProto upload file id; pieces_confirmed
-- counts upload.saveFilePart calls acknowledged by Telegram;
-- segment_digests concatenates the 32-byte BLAKE3 digests of the part's
-- completed stored segments (see contenthash.SegmentHasher), so a resumed
-- part continues its part hash. Deleting a session that still has parts is
-- refused: a part may already be a sent message.
CREATE TABLE upload_parts (
    upload_id        INTEGER NOT NULL REFERENCES upload_sessions (id) ON DELETE RESTRICT,
    part_no          INTEGER NOT NULL,
    account_id       INTEGER REFERENCES accounts (id) ON DELETE SET NULL,
    channel_id       INTEGER REFERENCES channels (id),
    tg_file_id       BIGINT  NOT NULL,
    pieces_total     INTEGER NOT NULL,
    pieces_confirmed INTEGER NOT NULL DEFAULT 0,
    plain_offset     BIGINT  NOT NULL,
    plain_size       BIGINT  NOT NULL,
    stored_size      BIGINT  NOT NULL,
    segment_digests  BLOB,
    part_hash        TEXT,
    message_id       BIGINT,
    PRIMARY KEY (upload_id, part_no)
);

CREATE TABLE jobs (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    kind         TEXT      NOT NULL,
    payload_json TEXT      NOT NULL DEFAULT '{}',
    state        TEXT      NOT NULL DEFAULT 'pending',
    run_at       TIMESTAMP NOT NULL,
    attempts     INTEGER   NOT NULL DEFAULT 0,
    lease_owner  TEXT,
    lease_until  TIMESTAMP,
    last_error   TEXT,
    dedupe_key   TEXT,
    created_at   TIMESTAMP NOT NULL
);
CREATE INDEX jobs_state_run_at ON jobs (state, run_at);
CREATE UNIQUE INDEX jobs_active_dedupe_key
    ON jobs (dedupe_key) WHERE state IN ('pending', 'running');

-- +goose Down
DROP TABLE jobs;
DROP TABLE upload_parts;
DROP TABLE upload_sessions;
DROP TABLE file_parts;
DROP TABLE nodes;
DROP TABLE account_channels;
DROP TABLE channels;
DROP TABLE account_usage;
DROP TABLE accounts;
DROP TABLE settings;
DROP TABLE sessions;
DROP TABLE users;
