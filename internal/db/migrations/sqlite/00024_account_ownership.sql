-- +goose Up
ALTER TABLE accounts ADD COLUMN owner_user_id INTEGER REFERENCES users (id) ON DELETE RESTRICT;

UPDATE accounts
SET owner_user_id = COALESCE(
    (SELECT id FROM users WHERE role = 'admin' AND disabled_at IS NULL ORDER BY id LIMIT 1),
    (SELECT id FROM users ORDER BY id LIMIT 1)
)
WHERE owner_user_id IS NULL;

CREATE INDEX accounts_owner_user_id ON accounts (owner_user_id);

-- +goose Down
DROP INDEX accounts_owner_user_id;
ALTER TABLE accounts DROP COLUMN owner_user_id;
