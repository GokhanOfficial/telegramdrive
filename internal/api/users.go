package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

type adminUser struct {
	bandwidthTotals
	ID          string     `json:"id"`
	Username    string     `json:"username"`
	Role        string     `json:"role"`
	Quota       *int64     `json:"quota_bytes"`
	Used        int64      `json:"used_bytes"`
	Disabled    bool       `json:"disabled"`
	TOTPEnabled bool       `json:"totp_enabled"`
	Created     time.Time  `json:"created_at"`
	LastSeen    *time.Time `json:"last_seen_at"`
}

const adminUserSelect = `SELECT u.id, u.username, u.role, u.quota_bytes,
	COALESCE((SELECT SUM(n.size) FROM nodes n WHERE n.user_id = u.id), 0),
	u.disabled_at IS NOT NULL, u.totp_secret_enc IS NOT NULL, u.created_at,
	(SELECT MAX(s.last_seen) FROM sessions s WHERE s.user_id = u.id),
	COALESCE(b.uploaded_bytes, 0), COALESCE(b.downloaded_bytes, 0)
	FROM users u LEFT JOIN user_bandwidth b ON b.user_id = u.id`

func scanAdminUser(row interface{ Scan(...any) error }) (adminUser, error) {
	var u adminUser
	var id int64
	// SQLite returns an aggregate over a timestamp as text.
	var lastSeen nullableTime
	err := row.Scan(&id, &u.Username, &u.Role, &u.Quota, &u.Used, &u.Disabled,
		&u.TOTPEnabled, &u.Created, &lastSeen, &u.UploadedBytes, &u.DownloadedBytes)
	u.ID = strconv.FormatInt(id, 10)
	u.LastSeen = lastSeen.value
	return u, err
}

type nullableTime struct{ value *time.Time }

func (t *nullableTime) Scan(value any) error {
	switch v := value.(type) {
	case nil:
		t.value = nil
	case time.Time:
		t.value = &v
	case string:
		result, err := time.Parse("2006-01-02 15:04:05.999999999-07:00", v)
		if err != nil {
			return err
		}
		t.value = &result
	default:
		return errors.New("unexpected timestamp type")
	}
	return nil
}

func administrator(next sessionHandler) sessionHandler {
	return func(w http.ResponseWriter, r *http.Request, u user, key string) {
		if u.Role != "admin" {
			problem(w, http.StatusForbidden, "forbidden", "Administrator access required")
			return
		}
		next(w, r, u, key)
	}
}

func (s *server) listUsers(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	rows, err := s.db.QueryContext(r.Context(), adminUserSelect+" ORDER BY u.id")
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	users := make([]adminUser, 0)
	for rows.Next() {
		u, err := scanAdminUser(rows)
		if err != nil {
			failed(w, r, err)
			return
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"users": users})
}

func (s *server) createUser(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Role     string `json:"role"`
		Quota    *int64 `json:"quota_bytes"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !usernamePattern.MatchString(body.Username) || len(body.Password) < 12 || len(body.Password) > 1024 ||
		(body.Role != "admin" && body.Role != "user") || (body.Quota != nil && *body.Quota < 0) {
		problem(w, http.StatusBadRequest, "invalid_user", "Invalid username, password, role or quota")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	ctx := r.Context()
	var id int64
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO users
		(username, password_hash, role, quota_bytes, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (username) DO NOTHING RETURNING id`),
		body.Username, hashPassword(body.Password), body.Role, body.Quota, time.Now().UTC()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		problem(w, http.StatusConflict, "username_conflict", "Username already exists")
		return
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	result, err := scanAdminUser(s.db.QueryRowContext(ctx, s.db.Rebind(adminUserSelect+" WHERE u.id = ?"), id))
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusCreated, result)
}

var errLastAdmin = errors.New("at least one active administrator is required")
var errUserInUse = errors.New("user owns files, channels or unfinished uploads")

func (s *server) deleteUser(w http.ResponseWriter, r *http.Request, u user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid user ID")
		return
	}
	if strconv.FormatInt(id, 10) == u.ID {
		problem(w, http.StatusBadRequest, "cannot_delete_self", "You cannot delete your own account")
		return
	}
	ctx := r.Context()
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if s.db.Dialect == db.Postgres {
			// Serialize the last-admin check with role and status changes.
			if _, err := tx.ExecContext(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		if err := s.lockTree(ctx, tx, id); err != nil {
			return err
		}
		var activeAdmin bool
		if err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT role = 'admin' AND disabled_at IS NULL FROM users WHERE id = ?"),
			id).Scan(&activeAdmin); err != nil {
			return err
		}
		if activeAdmin {
			var otherAdmin bool
			if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM users
				WHERE role = 'admin' AND disabled_at IS NULL AND id <> ?)`), id).Scan(&otherAdmin); err != nil {
				return err
			}
			if !otherAdmin {
				return errLastAdmin
			}
		}
		// Root ID 0 is virtual. Rows with a NULL parent are real top-level entries.
		var inUse bool
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT
			EXISTS (SELECT 1 FROM nodes WHERE user_id = ?) OR
			EXISTS (SELECT 1 FROM channels WHERE owner_user_id = ?) OR
			EXISTS (SELECT 1 FROM accounts WHERE owner_user_id = ?) OR
			EXISTS (SELECT 1 FROM upload_sessions WHERE user_id = ? AND state <> 'completed')`),
			id, id, id, id).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return errUserInUse
		}
		for _, query := range []string{
			`DELETE FROM upload_parts WHERE upload_id IN
				(SELECT id FROM upload_sessions WHERE user_id = ? AND state = 'completed')`,
			"DELETE FROM upload_sessions WHERE user_id = ? AND state = 'completed'",
			"DELETE FROM invites WHERE used_by = ?",
			// Sessions, application passwords, S3 credentials and OIDC identities cascade.
			"DELETE FROM users WHERE id = ?",
		} {
			if _, err := tx.ExecContext(ctx, s.db.Rebind(query), id); err != nil {
				return err
			}
		}
		return nil
	})
	switch {
	case errors.Is(err, errLastAdmin):
		problem(w, http.StatusConflict, "last_admin", "At least one active administrator is required")
	case errors.Is(err, errUserInUse):
		problem(w, http.StatusConflict, "user_in_use", "User owns files, Telegram accounts, channels or unfinished uploads")
	case err != nil:
		failed(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *server) updateUser(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid user ID")
		return
	}
	var body struct {
		Role     *string         `json:"role"`
		Password *string         `json:"password"`
		Quota    json.RawMessage `json:"quota_bytes"`
		Disabled *bool           `json:"disabled"`
	}
	if !decode(w, r, &body) {
		return
	}
	var quota *int64
	if (body.Role != nil && *body.Role != "admin" && *body.Role != "user") ||
		(len(body.Quota) > 0 && (json.Unmarshal(body.Quota, &quota) != nil || (quota != nil && *quota < 0))) ||
		(body.Password != nil && (len(*body.Password) < 12 || len(*body.Password) > 1024)) {
		problem(w, http.StatusBadRequest, "invalid_user", "Invalid password, role or quota")
		return
	}
	var password *string
	if body.Password != nil {
		if !s.limitPasswords(w, r) {
			return
		}
		defer func() { <-s.passwordWork }()
		hash := hashPassword(*body.Password)
		password = &hash
	}
	ctx := r.Context()
	var result adminUser
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if s.db.Dialect == db.Postgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		var role string
		var disabledAt *time.Time
		var currentQuota *int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT role, disabled_at, quota_bytes FROM users WHERE id = ?"),
			id).Scan(&role, &disabledAt, &currentQuota); err != nil {
			return err
		}
		if body.Role != nil {
			role = *body.Role
		}
		if body.Disabled != nil {
			if *body.Disabled && disabledAt == nil {
				now := time.Now().UTC()
				disabledAt = &now
			} else if !*body.Disabled {
				disabledAt = nil
			}
		}
		if len(body.Quota) != 0 {
			currentQuota = quota
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE users SET role = ?, disabled_at = ?, quota_bytes = ?,
			password_hash = COALESCE(?, password_hash) WHERE id = ?`),
			role, disabledAt, currentQuota, password, id); err != nil {
			return err
		}
		var adminExists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE role = 'admin' AND disabled_at IS NULL)").Scan(&adminExists); err != nil {
			return err
		}
		if !adminExists {
			return errLastAdmin
		}
		if disabledAt != nil || password != nil {
			if err := s.revokeDriveCredentials(ctx, tx, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM sessions WHERE user_id = ?"), id); err != nil {
				return err
			}
		}
		result, err = scanAdminUser(tx.QueryRowContext(ctx, s.db.Rebind(adminUserSelect+" WHERE u.id = ?"), id))
		return err
	})
	if errors.Is(err, errLastAdmin) {
		problem(w, http.StatusConflict, "last_admin", "At least one active administrator is required")
		return
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, result)
}
