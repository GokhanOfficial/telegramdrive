package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
	"golang.org/x/crypto/argon2"
)

const (
	sessionCookie = "tgd_session"
	sessionTTL    = 30 * 24 * time.Hour
)

var (
	usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,32}$`)
	errAlreadySetup = errors.New("initial administrator already exists")
)

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
}

type user struct {
	bandwidthTotals
	ID          string `json:"id"`
	Username    string `json:"username"`
	Role        string `json:"role"`
	Locale      string `json:"locale"`
	Quota       *int64 `json:"quota_bytes"`
	Used        int64  `json:"used_bytes"`
	Root        string `json:"root_id"`
	TOTPEnabled bool   `json:"totp_enabled"`
	HasPassword bool   `json:"has_password"`
}

type loginWindow struct {
	count   int
	expires time.Time
}

type sessionHandler func(http.ResponseWriter, *http.Request, user, string)

const sessionUserFields = `u.id, u.username, u.role, u.locale, u.quota_bytes, u.totp_secret_enc IS NOT NULL, u.password_hash <> ''`

func scanUser(row *sql.Row) (user, error) {
	var u user
	var id int64
	err := row.Scan(&id, &u.Username, &u.Role, &u.Locale, &u.Quota, &u.TOTPEnabled, &u.HasPassword)
	u.ID = strconv.FormatInt(id, 10)
	u.Root = "0"
	return u, err
}

func (s *server) userByID(ctx context.Context, id int64) (user, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT `+sessionUserFields+`
		FROM users u WHERE u.id = ? AND u.disabled_at IS NULL`), id))
}

func passwordDigest(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 1, 32)
}

func hashPassword(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	return "argon2id$v=19$m=65536,t=3,p=1$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(passwordDigest(password, salt))
}

func matchesPassword(password, encoded string) bool {
	fields := strings.Split(encoded, "$")
	salt := make([]byte, 16)
	var expected []byte
	if len(fields) == 5 && fields[0] == "argon2id" && fields[1] == "v=19" && fields[2] == "m=65536,t=3,p=1" {
		if decoded, err := hex.DecodeString(fields[3]); err == nil && len(decoded) == len(salt) {
			salt = decoded
			expected, _ = hex.DecodeString(fields[4])
		}
	}
	return subtle.ConstantTimeCompare(passwordDigest(password, salt), expected) == 1
}

func (s *server) limitPasswords(w http.ResponseWriter, r *http.Request) bool {
	host := clientIP(r)
	now := time.Now()
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	window := s.logins[host]
	if !now.Before(window.expires) {
		window = loginWindow{expires: now.Add(time.Minute)}
	}
	if len(s.logins) >= 4096 {
		for key, entry := range s.logins {
			if !now.Before(entry.expires) {
				delete(s.logins, key)
			}
		}
	}
	if window.count < 12 && len(s.logins) < 4096 {
		select {
		case s.passwordWork <- struct{}{}:
			window.count++
			s.logins[host] = window
			return true
		default:
		}
	}
	w.Header().Set("Retry-After", "5")
	problem(w, http.StatusTooManyRequests, "rate_limited", "Try again later")
	return false
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

const sessionUserQuery = `SELECT ` + sessionUserFields + `
	FROM users u JOIN sessions s ON s.user_id = u.id
	WHERE s.token_hash = ? AND s.expires_at > ? AND u.disabled_at IS NULL`

func (s *server) authenticated(next sessionHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err != nil || len(cookie.Value) != 64 {
			problem(w, http.StatusUnauthorized, "unauthenticated", "Sign in required")
			return
		}
		key := tokenHash(cookie.Value)
		now := time.Now().UTC()
		u, err := scanUser(s.db.QueryRowContext(r.Context(), s.db.Rebind(sessionUserQuery), key, now))
		if errors.Is(err, sql.ErrNoRows) {
			problem(w, http.StatusUnauthorized, "unauthenticated", "Sign in required")
			return
		}
		if err != nil {
			failed(w, r, err)
			return
		}
		_, err = s.db.ExecContext(r.Context(), s.db.Rebind(`UPDATE sessions SET last_seen = ?
			WHERE token_hash = ? AND last_seen < ?`), now, key, now.Add(-5*time.Minute))
		if err != nil {
			failed(w, r, err)
			return
		}
		next(w, r, u, key)
	}
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, seconds int) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/",
		HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteLaxMode, MaxAge: seconds})
}

func (s *server) startSession(ctx context.Context, tx *sql.Tx, id int64, userAgent string) (string, error) {
	raw := make([]byte, 32)
	rand.Read(raw)
	token := hex.EncodeToString(raw)
	now := time.Now().UTC()
	_, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO sessions
		(token_hash, user_id, created_at, expires_at, last_seen, user_agent) VALUES (?, ?, ?, ?, ?, ?)`),
		tokenHash(token), id, now, now.Add(sessionTTL), now, userAgent)
	return token, err
}

func (s *server) writeMe(w http.ResponseWriter, r *http.Request, status int, u user) {
	defs, err := s.settings(r.Context())
	if err != nil {
		failed(w, r, err)
		return
	}
	enabled, locked, err := s.vaultStatus(r.Context())
	if err != nil {
		failed(w, r, err)
		return
	}
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	var ready bool
	var accountCount, channelCount int
	err = s.db.QueryRowContext(r.Context(), s.db.Rebind(`SELECT
		(SELECT COUNT(*) FROM accounts WHERE owner_user_id = ? AND enabled = TRUE AND (kind = 'bot' OR is_premium = TRUE)),
		(SELECT COUNT(*) FROM channels WHERE owner_user_id = ? AND active = TRUE),
		EXISTS (SELECT 1 FROM channels c JOIN account_channels ac ON ac.channel_id = c.id
			JOIN accounts a ON a.id = ac.account_id AND a.owner_user_id = c.owner_user_id
			WHERE c.owner_user_id = ? AND c.active = TRUE AND ac.is_admin = TRUE AND a.enabled = TRUE
			AND (a.kind = 'bot' OR a.is_premium = TRUE)),
		COALESCE(b.uploaded_bytes, 0), COALESCE(b.downloaded_bytes, 0),
		COALESCE((SELECT SUM(n.size) FROM nodes n WHERE n.user_id = u.id), 0)
		FROM users u LEFT JOIN user_bandwidth b ON b.user_id = u.id WHERE u.id = ?`),
		owner, owner, owner, owner).Scan(&accountCount, &channelCount, &ready, &u.UploadedBytes, &u.DownloadedBytes, &u.Used)
	if err != nil {
		failed(w, r, err)
		return
	}
	concurrency, err := s.uploadConcurrency(r.Context(), defs)
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, status, map[string]any{"user": u, "encryption_enabled": enabled, "key_locked": locked,
		"storage_ready": ready, "own_accounts_count": accountCount, "own_channels_count": channelCount, "config": map[string]int64{
			"dedup_min_bytes":      settingValue(defs, "dedup-min-bytes", int64(50_000_000)),
			"upload_concurrency":   concurrency,
			"trash_retention_days": settingValue(defs, "trash-days", int64(30)), "max_path_bytes": int64(caption.MaxPathLen()),
		}})
}

func (s *server) me(w http.ResponseWriter, r *http.Request, u user, _ string) {
	s.writeMe(w, r, http.StatusOK, u)
}

var errPasswordTOTPRequired = errors.New("password change requires a TOTP code")

func (s *server) changePassword(w http.ResponseWriter, r *http.Request, u user, sessionKey string) {
	if s.config.OIDC.Enabled && s.config.OIDC.DisablePasswordLogin {
		problem(w, http.StatusForbidden, "password_login_disabled", "Password sign-in is disabled")
		return
	}
	if !u.HasPassword {
		problem(w, http.StatusBadRequest, "password_not_set", "No password is set for this user")
		return
	}
	var body struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
		Code    string `json:"totp_code"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.New) < 12 || len(body.New) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_password", "Choose a password between 12 and 1024 bytes")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	ctx := r.Context()
	id, _ := strconv.ParseInt(u.ID, 10, 64)
	var encoded string
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT password_hash FROM users WHERE id = ?"), id).Scan(&encoded); err != nil {
		failed(w, r, err)
		return
	}
	if len(body.Current) > 1024 || !matchesPassword(body.Current, encoded) {
		problem(w, http.StatusForbidden, "invalid_credentials", "Invalid credentials")
		return
	}
	next := hashPassword(body.New)
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT totp_secret_enc, totp_last_step FROM users WHERE id = ? AND password_hash = ? AND disabled_at IS NULL"
		if s.db.Dialect == db.Postgres {
			query += " FOR UPDATE"
		}
		var sealed []byte
		var last *int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(query), id, encoded).Scan(&sealed, &last); err != nil {
			return err
		}
		now := time.Now().UTC()
		// Check the session after locking the user. A concurrent change
		// may have revoked it while this request verified the password.
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT token_hash FROM sessions
			WHERE token_hash = ? AND user_id = ? AND expires_at > ?`), sessionKey, id, now).Scan(new(string)); err != nil {
			return err
		}
		if len(sealed) != 0 {
			if body.Code == "" {
				return errPasswordTOTPRequired
			}
			key, err := loadKey(s.totpKeyFile)
			if err != nil {
				return err
			}
			secret, err := session.Open(key, sealed)
			if err != nil {
				return err
			}
			step, ok := matchTOTP(secret, body.Code, now, last)
			clear(secret)
			if !ok {
				return errTOTP
			}
			last = &step
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE users SET password_hash = ?, totp_last_step = ? WHERE id = ?"), next, last, id); err != nil {
			return err
		}
		if err := s.revokeDriveCredentials(ctx, tx, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?"), id, sessionKey)
		return err
	})
	switch {
	case errors.Is(err, errPasswordTOTPRequired):
		problem(w, http.StatusUnauthorized, "totp_required", "An unused authentication code is required")
	case errors.Is(err, errTOTP):
		problem(w, http.StatusForbidden, "invalid_totp", "Invalid or already used authentication code")
	case errors.Is(err, sql.ErrNoRows):
		problem(w, http.StatusForbidden, "invalid_credentials", "Invalid credentials")
	case err != nil:
		failed(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *server) updateMe(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		Locale string `json:"locale"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Locale != "en" && body.Locale != "tr" {
		problem(w, http.StatusBadRequest, "invalid_locale", "Unsupported locale")
		return
	}
	id, _ := strconv.ParseInt(u.ID, 10, 64)
	if _, err := s.db.ExecContext(r.Context(), s.db.Rebind("UPDATE users SET locale = ? WHERE id = ?"), body.Locale, id); err != nil {
		failed(w, r, err)
		return
	}
	u.Locale = body.Locale
	s.writeMe(w, r, http.StatusOK, u)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request, _ user, key string) {
	if _, err := s.db.ExecContext(r.Context(), s.db.Rebind("DELETE FROM sessions WHERE token_hash = ?"), key); err != nil {
		failed(w, r, err)
		return
	}
	s.cancelQRSession(key)
	setSessionCookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) bootstrap(w http.ResponseWriter, r *http.Request) {
	var body credentials
	if !decode(w, r, &body) {
		return
	}
	if !usernamePattern.MatchString(body.Username) || len(body.Password) < 12 || len(body.Password) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_credentials", "Choose a username and a password of at least 12 bytes")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	encoded := hashPassword(body.Password)
	ctx := r.Context()
	var id int64
	var token string
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		// SQLite takes its writer lock at BeginTx. PostgreSQL serializes
		// bootstrap against other inserts with this transaction-scoped lock.
		if s.db.Dialect == db.Postgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE role = 'admin')").Scan(&exists); err != nil {
			return err
		}
		if exists {
			return errAlreadySetup
		}
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO users
			(username, password_hash, role, created_at) VALUES (?, ?, 'admin', ?)
			ON CONFLICT (username) DO UPDATE SET password_hash = excluded.password_hash, role = 'admin', disabled_at = NULL
			WHERE users.password_hash = '' AND users.disabled_at IS NOT NULL RETURNING id`),
			body.Username, encoded, time.Now().UTC()).Scan(&id); err != nil {
			return err
		}
		var err error
		token, err = s.startSession(ctx, tx, id, r.UserAgent())
		return err
	})
	if errors.Is(err, errAlreadySetup) {
		problem(w, http.StatusConflict, "setup_complete", "An administrator already exists")
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		problem(w, http.StatusConflict, "username_conflict", "Username already exists")
		return
	}
	s.finishLogin(w, r, id, token, http.StatusCreated, err)
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	if s.config.OIDC.Enabled && s.config.OIDC.DisablePasswordLogin {
		problem(w, http.StatusForbidden, "password_login_disabled", "Password sign-in is disabled")
		return
	}
	var body credentials
	if !decode(w, r, &body) {
		return
	}
	if len(body.Password) > 1024 || !usernamePattern.MatchString(body.Username) {
		problem(w, http.StatusUnauthorized, "invalid_credentials", "Invalid credentials")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	ctx := r.Context()
	var id int64
	var encoded string
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id, password_hash
		FROM users WHERE username = ? AND disabled_at IS NULL`), body.Username).Scan(&id, &encoded)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		failed(w, r, err)
		return
	}
	if err != nil || encoded == "" || !matchesPassword(body.Password, encoded) {
		problem(w, http.StatusUnauthorized, "invalid_credentials", "Invalid credentials")
		return
	}
	var token string
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT totp_secret_enc, totp_last_step FROM users WHERE id = ? AND disabled_at IS NULL AND password_hash = ?"
		if s.db.Dialect == db.Postgres {
			query += " FOR UPDATE"
		}
		var sealed []byte
		var last *int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(query), id, encoded).Scan(&sealed, &last); err != nil {
			return err
		}
		if len(sealed) != 0 {
			key, err := loadKey(s.totpKeyFile)
			if err != nil {
				return err
			}
			secret, err := session.Open(key, sealed)
			if err != nil {
				return err
			}
			step, ok := matchTOTP(secret, body.TOTPCode, time.Now(), last)
			clear(secret)
			if !ok {
				return errTOTP
			}
			if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE users SET totp_last_step = ? WHERE id = ?"), step, id); err != nil {
				return err
			}
		}
		var err error
		token, err = s.startSession(ctx, tx, id, r.UserAgent())
		return err
	})
	if errors.Is(err, errTOTP) {
		problem(w, http.StatusUnauthorized, "totp_required", "An unused authentication code is required")
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		problem(w, http.StatusUnauthorized, "invalid_credentials", "Invalid credentials")
		return
	}
	s.finishLogin(w, r, id, token, http.StatusOK, err)
}

func (s *server) finishLogin(w http.ResponseWriter, r *http.Request, id int64, token string, status int, err error) {
	if err != nil {
		failed(w, r, err)
		return
	}
	u, err := s.userByID(r.Context(), id)
	if err != nil {
		failed(w, r, err)
		return
	}
	setSessionCookie(w, r, token, int(sessionTTL/time.Second))
	s.writeMe(w, r, status, u)
}
