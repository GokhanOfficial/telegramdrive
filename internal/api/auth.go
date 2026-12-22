package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
)

// recentSignIn is how fresh a sign-in must be to create long-lived
// credentials. It matches privileged_session_max_age of the bundled Kratos.
const recentSignIn = 15 * time.Minute

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,32}$`)

type user struct {
	bandwidthTotals
	ID       string `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email,omitempty"`
	Name     string `json:"name,omitempty"`
	Role     string `json:"role"`
	Locale   string `json:"locale"`
	Quota    *int64 `json:"quota_bytes"`
	Used     int64  `json:"used_bytes"`
	Root     string `json:"root_id"`
}

type loginWindow struct {
	count   int
	expires time.Time
}

// sessionHandler receives the signed-in user and the Kratos session ID.
type sessionHandler func(http.ResponseWriter, *http.Request, user, string)

// countAttempt admits up to 12 attempts a minute for key.
func (s *server) countAttempt(key string) bool {
	now := time.Now()
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	window := s.logins[key]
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
	if window.count >= 12 || len(s.logins) >= 4096 {
		return false
	}
	window.count++
	s.logins[key] = window
	return true
}

func rateLimited(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	problem(w, http.StatusTooManyRequests, "rate_limited", "Try again later")
}

// limitPasswords admits one expensive or guessable secret check. The caller
// releases its passwordWork slot.
func (s *server) limitPasswords(w http.ResponseWriter, r *http.Request) bool {
	select {
	case s.passwordWork <- struct{}{}:
		if s.countAttempt(clientIP(r)) {
			return true
		}
		<-s.passwordWork
	default:
	}
	rateLimited(w)
	return false
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func sessionCookie(r *http.Request) string {
	cookie, err := r.Cookie(kratos.SessionCookie)
	if err != nil {
		return ""
	}
	return cookie.Value
}

// currentUser resolves the browser session of a request.
func (s *server) currentUser(r *http.Request) (user, kratos.Session, error) {
	session, err := s.sessions.Get(r.Context(), sessionCookie(r))
	if err != nil {
		return user{}, session, err
	}
	u, err := s.resolveIdentity(r.Context(), session.Identity)
	return u, session, err
}

func (s *server) authenticated(next sessionHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, session, err := s.currentUser(r)
		if err != nil {
			signInProblem(w, r, err)
			return
		}
		next(w, r, u, session.ID)
	}
}

func signInProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, kratos.ErrNoSession):
		problem(w, http.StatusUnauthorized, "unauthenticated", "Sign in required")
	case errors.Is(err, kratos.ErrSecondFactorRequired):
		problem(w, http.StatusUnauthorized, "second_factor_required", "Complete the second sign-in step")
	case errors.Is(err, errAccountDisabled):
		problem(w, http.StatusForbidden, "account_disabled", "This account is disabled")
	case errors.Is(err, errLinkAmbiguous):
		problem(w, http.StatusConflict, "account_link_ambiguous", "Several existing accounts match this identity")
	case errors.Is(err, kratos.ErrUnavailable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		if r.Context().Err() == nil {
			slog.WarnContext(r.Context(), "identity server unavailable", "error", err)
		}
		authUnavailable(w)
	default:
		failed(w, r, err)
	}
}

// authUnavailable says nothing about the session, so clients retry instead of
// signing out.
func authUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	problem(w, http.StatusServiceUnavailable, "auth_unavailable", "The sign-in service is not reachable")
}

// recentlySignedIn lets a request through only when the person proved who they
// are a short while ago, so a stolen session cannot mint lasting credentials.
func (s *server) recentlySignedIn(next sessionHandler) sessionHandler {
	return func(w http.ResponseWriter, r *http.Request, u user, id string) {
		session, err := s.sessions.Get(r.Context(), sessionCookie(r))
		if err == nil && time.Since(session.AuthenticatedAt) > recentSignIn {
			session, err = s.sessions.Refresh(r.Context(), sessionCookie(r))
		}
		if err != nil {
			signInProblem(w, r, err)
			return
		}
		if time.Since(session.AuthenticatedAt) > recentSignIn {
			problem(w, http.StatusForbidden, "reauthentication_required", "Confirm your identity again")
			return
		}
		next(w, r, u, id)
	}
}

// authConfig tells the sign-in page where Kratos is.
func (s *server) authConfig(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, map[string]any{
		"kratos_public_url":   s.config.Kratos.PublicURL,
		"portal_settings_url": s.config.Kratos.PortalSettingsURL,
		"invite_signup":       s.config.Kratos.ProxyPath() != "",
	})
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

// logout drops the session here. The browser ends it at Kratos.
func (s *server) logout(w http.ResponseWriter, _ *http.Request, _ user, session string) {
	s.sessions.End(session)
	s.cancelQRSession(session)
	w.WriteHeader(http.StatusNoContent)
}
