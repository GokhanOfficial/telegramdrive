package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

var identityPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// LinkUser points an existing user at a Kratos identity and enables it. It is
// the operator's path for accounts no automatic rule can match: former
// password accounts, and users rebuilt by recovery, which start disabled. An
// identity that already signed in elsewhere moves here; the user it leaves
// behind is reported and keeps its data.
func LinkUser(ctx context.Context, database *db.DB, username, identity string) (previous string, err error) {
	if !identityPattern.MatchString(identity) {
		return "", errors.New("the identity must be a Kratos identity ID (a lowercase UUID)")
	}
	err = database.InTx(ctx, func(tx *sql.Tx) error {
		if err := lockUsers(ctx, database, tx); err != nil {
			return err
		}
		var id int64
		err := tx.QueryRowContext(ctx, database.Rebind("SELECT id FROM users WHERE username = ?"), username).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("user %q does not exist", username)
		}
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, database.Rebind(`UPDATE users SET kratos_id = NULL
			WHERE kratos_id = ? AND id <> ? RETURNING username`), identity, id).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, database.Rebind("UPDATE users SET kratos_id = ?, disabled_at = NULL WHERE id = ?"), identity, id)
		return err
	})
	return previous, err
}
