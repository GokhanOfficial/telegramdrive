package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
)

var (
	errAccountDisabled = errors.New("account is disabled")
	// errLinkAmbiguous stops linking when several users match: guessing could
	// hand one person's files to another.
	errLinkAmbiguous = errors.New("several users match the identity")
)

// identityRole decides who is an administrator. It fails closed: only the role
// in metadata_public, which people cannot edit themselves, or a verified
// address on the ADMIN_EMAILS list grants it.
func (s *server) identityRole(id kratos.Identity) string {
	if id.Role != "" && id.Role == s.config.Kratos.AdminRole {
		return "admin"
	}
	if id.EmailVerified && id.Email != "" && slices.ContainsFunc(s.config.Kratos.Emails(), func(email string) bool {
		return strings.EqualFold(email, id.Email)
	}) {
		return "admin"
	}
	return "user"
}

type identityUser struct {
	user
	id       int64
	disabled bool
	lastSeen *time.Time
}

func (s *server) userByIdentity(ctx context.Context, id string) (identityUser, error) {
	var u identityUser
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id, username, role, locale, quota_bytes,
		disabled_at IS NOT NULL, last_seen_at FROM users WHERE kratos_id = ?`), id).
		Scan(&u.id, &u.Username, &u.Role, &u.Locale, &u.Quota, &u.disabled, &u.lastSeen)
	u.ID = strconv.FormatInt(u.id, 10)
	u.Root = "0"
	return u, err
}

// userByID returns an enabled user.
func (s *server) userByID(ctx context.Context, id int64) (user, error) {
	u := user{ID: strconv.FormatInt(id, 10), Root: "0"}
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT username, role, locale, quota_bytes
		FROM users WHERE id = ? AND disabled_at IS NULL`), id).Scan(&u.Username, &u.Role, &u.Locale, &u.Quota)
	return u, err
}

// resolveIdentity returns the drive user behind a Kratos identity. The first
// time an identity is seen it takes over the account it had before Kratos, or
// gets a new one. The role always follows the identity; the column is a copy
// for listings and the last-administrator check.
func (s *server) resolveIdentity(ctx context.Context, id kratos.Identity) (user, error) {
	u, err := s.userByIdentity(ctx, id.ID)
	if errors.Is(err, sql.ErrNoRows) {
		if err = s.adoptIdentity(ctx, id); err == nil {
			u, err = s.userByIdentity(ctx, id.ID)
		}
	}
	if err != nil {
		return user{}, err
	}
	if role := s.identityRole(id); u.Role != role {
		if _, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE users SET role = ? WHERE id = ?"), role, u.id); err != nil {
			return user{}, err
		}
		slog.InfoContext(ctx, "user role follows identity", "user_id", u.id, "role", role)
		u.Role = role
	}
	if u.disabled {
		return user{}, errAccountDisabled
	}
	if now := time.Now().UTC(); u.lastSeen == nil || now.Sub(*u.lastSeen) > 5*time.Minute {
		if _, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE users SET last_seen_at = ? WHERE id = ?"), now, u.id); err != nil {
			return user{}, err
		}
	}
	u.Email, u.Name = id.Email, id.Name
	return u.user, nil
}

// adoptIdentity links or creates the user in one serialized transaction, so
// parallel first requests agree on a single account.
func (s *server) adoptIdentity(ctx context.Context, id kratos.Identity) error {
	return s.db.InTx(ctx, func(tx *sql.Tx) error {
		// SQLite takes its writer lock at BeginTx.
		if err := lockUsers(ctx, s.db, tx); err != nil {
			return err
		}
		var existing int64
		err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT id FROM users WHERE kratos_id = ?"), id.ID).Scan(&existing)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		owner, matched, err := s.legacyUser(ctx, tx, id)
		if err != nil {
			if errors.Is(err, errLinkAmbiguous) {
				slog.WarnContext(ctx, "identity matches several users; use `telegramdrive admin link-user`", "identity", id.ID)
			}
			return err
		}
		if owner == 0 {
			_, err := s.createIdentityUser(ctx, tx, id)
			return err
		}
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE users SET kratos_id = ?
			WHERE id = ? AND kratos_id IS NULL RETURNING id`), id.ID, owner).Scan(&owner); err != nil {
			return fmt.Errorf("link user %d: %w", owner, err)
		}
		slog.InfoContext(ctx, "existing user linked to identity", "user_id", owner, "identity", id.ID, "matched_by", matched)
		return nil
	})
}

func lockUsers(ctx context.Context, database *db.DB, tx *sql.Tx) error {
	if database.Dialect != db.Postgres {
		return nil
	}
	_, err := tx.ExecContext(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE")
	return err
}

// legacyUser finds the unlinked user this identity had before Kratos: by the
// subject the operator recorded in metadata_public, then by verified email.
// Zero means there is none. Usernames never match, since people pick them.
func (s *server) legacyUser(ctx context.Context, tx *sql.Tx, id kratos.Identity) (int64, string, error) {
	for _, rule := range []struct{ name, condition, value string }{
		{"legacy_casdoor_id", "i.subject = ?", id.LegacyCasdoorID},
		{"email", "LOWER(i.email) = ?", strings.ToLower(id.Email)},
	} {
		if rule.value == "" || (rule.name == "email" && !id.EmailVerified) {
			continue
		}
		var count int
		var owner sql.NullInt64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT COUNT(DISTINCT u.id), MIN(u.id)
			FROM user_oidc_identities i JOIN users u ON u.id = i.user_id
			WHERE u.kratos_id IS NULL AND `+rule.condition), rule.value).Scan(&count, &owner); err != nil {
			return 0, "", err
		}
		if count > 1 {
			return 0, "", errLinkAmbiguous
		}
		if count == 1 {
			return owner.Int64, rule.name, nil
		}
	}
	return 0, "", nil
}

// createIdentityUser adds the user of a new identity. A taken username gets a
// suffix.
func (s *server) createIdentityUser(ctx context.Context, tx *sql.Tx, id kratos.Identity) (int64, error) {
	base := deriveUsername(id.Username, id.Email, id.Name)
	for attempt := range 20 {
		candidate := base
		if attempt > 0 {
			suffix := fmt.Sprintf("-%d", attempt+1)
			if attempt >= 10 {
				suffix = "-" + hex.EncodeToString(randBytes(3))
			}
			candidate = base[:min(len(base), 32-len(suffix))] + suffix
		}
		var owner int64
		err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO users (username, role, created_at, kratos_id)
			VALUES (?, ?, ?, ?) ON CONFLICT (username) DO NOTHING RETURNING id`),
			candidate, s.identityRole(id), time.Now().UTC(), id.ID).Scan(&owner)
		if !errors.Is(err, sql.ErrNoRows) {
			return owner, err
		}
	}
	return 0, errors.New("could not allocate a unique username")
}

var nonUsernameChars = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

func deriveUsername(preferred, email, name string) string {
	local, _, _ := strings.Cut(email, "@")
	for _, raw := range []string{preferred, local, name} {
		cleaned := strings.Trim(nonUsernameChars.ReplaceAllString(strings.ToLower(raw), "."), ".-_")
		cleaned = strings.TrimRight(cleaned[:min(len(cleaned), 32)], ".-_")
		if usernamePattern.MatchString(cleaned) {
			return cleaned
		}
	}
	return "user"
}

func randBytes(size int) []byte {
	value := make([]byte, size)
	rand.Read(value)
	return value
}
