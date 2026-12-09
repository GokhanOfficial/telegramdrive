-- +goose Up
ALTER TABLE accounts ADD COLUMN telegram_id BIGINT;
ALTER TABLE accounts ADD COLUMN telegram_username TEXT;
CREATE UNIQUE INDEX accounts_telegram_id ON accounts (telegram_id);

-- +goose Down
DROP INDEX accounts_telegram_id;
ALTER TABLE accounts DROP COLUMN telegram_username;
ALTER TABLE accounts DROP COLUMN telegram_id;
