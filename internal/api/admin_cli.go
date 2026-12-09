package api

import (
	"context"
	"database/sql"
	"errors"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// ResetPassword resets an existing drive user's login from the local CLI
// and invalidates their sessions.
func ResetPassword(ctx context.Context, database *db.DB, username, password string) error {
	if !usernamePattern.MatchString(username) || len(password) < 12 || len(password) > 1024 {
		return errors.New("invalid username or password length")
	}
	hash := hashPassword(password)
	return database.InTx(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, database.Rebind("UPDATE users SET password_hash = ? WHERE username = ? RETURNING id"),
			hash, username).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("user does not exist")
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, database.Rebind("DELETE FROM sessions WHERE user_id = ?"), id)
		return err
	})
}
