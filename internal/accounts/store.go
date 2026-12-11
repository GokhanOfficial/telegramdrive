// Package accounts stores the Telegram accounts uploads are spread across
// (a bot pool and Premium user sessions), tracks their daily upload quota
// and FLOOD_WAIT pauses, and routes each part upload to an eligible account.
//
// Usage is counted per UTC day ('YYYY-MM-DD' from the injected clock). All
// timestamps come from the injected clock, never from SQL, and are stored
// in UTC truncated to microseconds (PostgreSQL's precision).
package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// Account kinds.
const (
	KindBot  = "bot"
	KindUser = "user"
)

// Default daily upload quotas, used when an account has none of its own
// (decimal GB, as the UI shows them).
const (
	DefaultBotDailyQuota     int64 = 150 * 1_000_000_000
	DefaultPremiumDailyQuota int64 = 100 * 1_000_000_000
)

// ErrNotPremium is returned by Add for a user session without Premium:
// non-Premium user sessions are never used for uploads.
var ErrNotPremium = errors.New("accounts: user session is not Premium")

// maxErrorLen bounds the stored last_error text.
const maxErrorLen = 4096

// Account is an upload account.
type Account struct {
	ID          int64
	OwnerUserID int64
	Kind        string // KindBot or KindUser
	Label       string
	Premium     bool
	// Enabled is false for an account the admin took out of rotation. Add
	// ignores it (new accounts start enabled); see SetEnabled.
	Enabled bool
	// DailyQuota is the daily upload quota in bytes. On Add, 0 means the
	// default for the kind; on reads it is the effective quota.
	DailyQuota int64
	// PausedUntil is zero unless the account was paused (e.g. FLOOD_WAIT);
	// the account is unusable before that instant. Ignored by Add.
	PausedUntil time.Time
}

// AccountStatus is an account with today's (UTC) usage.
type AccountStatus struct {
	Account
	UsedToday      int64
	RemainingToday int64 // DailyQuota - UsedToday, never negative
	LastError      string
}

// Store persists accounts and their usage. It is safe for concurrent use.
type Store struct {
	db    *db.DB
	clock func() time.Time
}

// NewStore returns a store on d. clock supplies every timestamp and the
// usage day; nil means time.Now.
func NewStore(d *db.DB, clock func() time.Time) *Store {
	if clock == nil {
		clock = time.Now
	}
	return &Store{db: d, clock: clock}
}

func (s *Store) now() time.Time { return dbTime(s.clock()) }

func dbTime(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// day is the UTC usage day of t.
func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// defaultQuota is the quota of an account without one of its own.
func defaultQuota(kind string) int64 {
	if kind == KindUser {
		return DefaultPremiumDailyQuota
	}
	return DefaultBotDailyQuota
}

// Add stores a new account with its encrypted session and returns its id.
// A user session must be Premium (ErrNotPremium otherwise). The account
// starts enabled whatever a.Enabled says.
func (s *Store) Add(ctx context.Context, a Account, sessionEnc []byte) (int64, error) {
	switch {
	case a.Kind == KindUser && !a.Premium:
		return 0, ErrNotPremium
	case a.Kind != KindBot && a.Kind != KindUser:
		return 0, fmt.Errorf("accounts: add: unknown kind %q", a.Kind)
	case a.DailyQuota < 0:
		return 0, fmt.Errorf("accounts: add: negative daily quota %d", a.DailyQuota)
	}
	var quota sql.NullInt64
	if a.DailyQuota > 0 {
		quota = sql.NullInt64{Int64: a.DailyQuota, Valid: true}
	}
	var id int64
	err := s.db.QueryRowContext(ctx, s.db.Rebind(
		`INSERT INTO accounts (kind, label, session_enc, is_premium, enabled, daily_quota_bytes, created_at, owner_user_id)
		 VALUES (?, ?, ?, ?, TRUE, ?, ?, NULLIF(CAST(? AS BIGINT), 0)) RETURNING id`),
		a.Kind, a.Label, sessionEnc, a.Premium, quota, s.now(), a.OwnerUserID).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("accounts: add: %w", err)
	}
	return id, nil
}

// List returns every account, ordered by id, with today's usage.
func (s *Store) List(ctx context.Context) ([]AccountStatus, error) {
	return s.listAt(ctx, s.now())
}

// listAt is List with usage taken from the UTC day of now.
func (s *Store) listAt(ctx context.Context, now time.Time) ([]AccountStatus, error) {
	return s.listOwnedAt(ctx, now, 0)
}

// ListOwned returns accounts belonging to a drive user, ordered by id.
func (s *Store) ListOwned(ctx context.Context, owner int64) ([]AccountStatus, error) {
	return s.listOwnedAt(ctx, s.now(), owner)
}

func (s *Store) listOwnedAt(ctx context.Context, now time.Time, owner int64) ([]AccountStatus, error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(
		`SELECT a.id, COALESCE(a.owner_user_id, 0), a.kind, a.label, a.is_premium, a.enabled, a.daily_quota_bytes,
		        a.paused_until, a.last_error, COALESCE(u.bytes_uploaded, 0)
		 FROM accounts a
		 LEFT JOIN account_usage u ON u.account_id = a.id AND u.day = ?
		 WHERE (? OR a.owner_user_id = ?)
		 ORDER BY a.id`), day(now), owner == 0, owner)
	if err != nil {
		return nil, fmt.Errorf("accounts: list: %w", err)
	}
	defer rows.Close()
	var out []AccountStatus
	for rows.Next() {
		var (
			st      AccountStatus
			quota   sql.NullInt64
			paused  sql.NullTime
			lastErr sql.NullString
		)
		if err := rows.Scan(&st.ID, &st.OwnerUserID, &st.Kind, &st.Label, &st.Premium, &st.Enabled, &quota,
			&paused, &lastErr, &st.UsedToday); err != nil {
			return nil, fmt.Errorf("accounts: list: %w", err)
		}
		st.DailyQuota = defaultQuota(st.Kind)
		if quota.Valid {
			st.DailyQuota = quota.Int64
		}
		if paused.Valid {
			st.PausedUntil = paused.Time.UTC()
		}
		st.LastError = lastErr.String
		st.RemainingToday = max(0, st.DailyQuota-st.UsedToday)
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("accounts: list: %w", err)
	}
	return out, nil
}

// RecordUpload adds bytes to account id's usage for today (UTC) and counts
// one request. Concurrent calls are safe: the row is upserted atomically.
func (s *Store) RecordUpload(ctx context.Context, id, bytes int64) error {
	return s.recordUploadAt(ctx, s.db, id, bytes, s.now())
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// chargeUpload serializes quota commits across routers. PostgreSQL takes a
// row lock before reading usage. SQLite has already taken its write lock.
func (s *Store) chargeUpload(ctx context.Context, tx *sql.Tx, id, bytes int64) error {
	query := "SELECT kind, daily_quota_bytes FROM accounts WHERE id = ?"
	if s.db.Dialect == db.Postgres {
		query += " FOR NO KEY UPDATE"
	}
	var kind string
	var quota sql.NullInt64
	if err := tx.QueryRowContext(ctx, s.db.Rebind(query), id).Scan(&kind, &quota); err != nil {
		return err
	}
	if !quota.Valid {
		quota.Int64 = defaultQuota(kind)
	}
	if bytes > quota.Int64 {
		return ErrNoAccount{}
	}
	now := s.now()
	var used int64
	if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT COALESCE((SELECT bytes_uploaded
		FROM account_usage WHERE account_id = ? AND day = ?), 0)`), id, day(now)).Scan(&used); err != nil {
		return err
	}
	if used > quota.Int64-bytes {
		return ErrNoAccount{RetryAt: nextUTCMidnight(now)}
	}
	return s.recordUploadAt(ctx, tx, id, bytes, now)
}

func (s *Store) recordUploadAt(ctx context.Context, executor executor, id, bytes int64, now time.Time) error {
	if bytes < 0 {
		return fmt.Errorf("accounts: record upload: negative size %d", bytes)
	}
	_, err := executor.ExecContext(ctx, s.db.Rebind(
		`INSERT INTO account_usage (account_id, day, bytes_uploaded, requests)
		 VALUES (?, ?, ?, 1)
		 ON CONFLICT (account_id, day) DO UPDATE SET
		   bytes_uploaded = account_usage.bytes_uploaded + excluded.bytes_uploaded,
		   requests = account_usage.requests + 1`),
		id, day(now), bytes)
	if err != nil {
		return fmt.Errorf("accounts: record upload for account %d: %w", id, err)
	}
	return nil
}

// Pause makes account id unusable until until and stores reason as its last
// error. A pause never shortens one already in force.
func (s *Store) Pause(ctx context.Context, id int64, until time.Time, reason string) error {
	until = dbTime(until)
	return s.update(ctx, "pause", id,
		`UPDATE accounts SET
		   paused_until = CASE WHEN paused_until IS NULL OR paused_until < ? THEN ? ELSE paused_until END,
		   last_error = ?
		 WHERE id = ?`, until, until, clipError(reason), id)
}

// SetEnabled takes account id out of rotation (false) or puts it back
// (true). Disabled accounts are never picked.
func (s *Store) SetEnabled(ctx context.Context, id int64, enabled bool) error {
	return s.update(ctx, "set enabled", id, `UPDATE accounts SET enabled = ? WHERE id = ?`, enabled, id)
}

// SetLastError stores msg as account id's last error; "" clears it.
func (s *Store) SetLastError(ctx context.Context, id int64, msg string) error {
	var v sql.NullString
	if msg != "" {
		v = sql.NullString{String: clipError(msg), Valid: true}
	}
	return s.update(ctx, "set last error", id, `UPDATE accounts SET last_error = ? WHERE id = ?`, v, id)
}

func (s *Store) update(ctx context.Context, op string, id int64, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, s.db.Rebind(query), args...)
	if err != nil {
		return fmt.Errorf("accounts: %s account %d: %w", op, id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("accounts: %s account %d: %w", op, id, err)
	} else if n == 0 {
		return fmt.Errorf("accounts: %s: no account %d", op, id)
	}
	return nil
}

// clipError bounds an error text and keeps it valid UTF-8 (PostgreSQL
// rejects anything else in TEXT).
func clipError(s string) string {
	if len(s) > maxErrorLen {
		s = s[:maxErrorLen]
	}
	return strings.ToValidUTF8(s, "")
}
