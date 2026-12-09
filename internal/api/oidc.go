package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

const (
	oidcStateCookie = "tgd_oidc_state"
	oidcSetupCookie = "tgd_oidc_setup"
	oidcStateTTL    = 10 * time.Minute
	oidcMaxStates   = 1024
)

type oidcClient struct {
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth2   oauth2.Config
	issuer   string
}

type oidcAuthState struct {
	nonce    string
	verifier string
	next     string
	expires  time.Time
}

type oidcPendingSetup struct {
	issuer            string
	subject           string
	email             string
	suggestedUsername string
	expires           time.Time
}

type oidcManager struct {
	mu         sync.Mutex
	client     *oidcClient
	httpClient *http.Client
	states     map[string]oidcAuthState
	pending    map[string]oidcPendingSetup
}

func newOIDCManager() *oidcManager {
	return &oidcManager{
		httpClient: &http.Client{Timeout: 10 * time.Second},
		states:     make(map[string]oidcAuthState),
		pending:    make(map[string]oidcPendingSetup),
	}
}

func (m *oidcManager) resolve(ctx context.Context, issuer, clientID, clientSecret, redirectURL, scopes string) (*oidcClient, error) {
	m.mu.Lock()
	if m.client != nil {
		c := m.client
		m.mu.Unlock()
		return c, nil
	}
	httpClient := m.httpClient
	m.mu.Unlock()

	ctx = oidc.ClientContext(ctx, httpClient)
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	scopeList := strings.Fields(scopes)
	if len(scopeList) == 0 {
		scopeList = []string{oidc.ScopeOpenID, "profile", "email"}
	}
	hasOpenID := false
	for _, sc := range scopeList {
		if sc == oidc.ScopeOpenID {
			hasOpenID = true
			break
		}
	}
	if !hasOpenID {
		scopeList = append([]string{oidc.ScopeOpenID}, scopeList...)
	}

	c := &oidcClient{
		provider: provider,
		verifier: provider.Verifier(&oidc.Config{ClientID: clientID}),
		oauth2: oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURL,
			Endpoint:     provider.Endpoint(),
			Scopes:       scopeList,
		},
		issuer: strings.TrimRight(issuer, "/"),
	}

	m.mu.Lock()
	if m.client == nil {
		m.client = c
	} else {
		c = m.client
	}
	m.mu.Unlock()
	return c, nil
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func safeNextPath(raw string) string {
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return raw
	}
	return "/files"
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type authProvidersResponse struct {
	Password             bool              `json:"password"`
	OIDC                 oidcProviderView  `json:"oidc"`
	SetupTokenConfigured bool              `json:"setup_token_configured"`
}

type oidcProviderView struct {
	Enabled     bool   `json:"enabled"`
	DisplayName string `json:"display_name,omitempty"`
	LoginURL    string `json:"login_url,omitempty"`
}

func (s *server) authProviders(w http.ResponseWriter, _ *http.Request) {
	view := oidcProviderView{Enabled: s.config.OIDC.Enabled}
	if s.config.OIDC.Enabled {
		view.DisplayName = s.config.OIDC.DisplayName
		view.LoginURL = "/api/auth/oidc/login"
	}
	allowLocal := !s.config.OIDC.Enabled || !s.config.OIDC.DisablePasswordLogin
	respond(w, http.StatusOK, authProvidersResponse{
		Password:             allowLocal,
		OIDC:                 view,
		SetupTokenConfigured: s.config.Setup.Token != "",
	})
}

func (s *server) oidcLogin(w http.ResponseWriter, r *http.Request) {
	if !s.config.OIDC.Enabled {
		problem(w, http.StatusNotFound, "oidc_disabled", "OIDC sign-in is not enabled")
		return
	}
	client, err := s.oidc.resolve(
		r.Context(),
		s.config.OIDC.Issuer,
		s.config.OIDC.ClientID,
		s.config.OIDC.ClientSecret,
		s.config.OIDC.RedirectURL,
		s.config.OIDC.Scopes,
	)
	if err != nil {
		slog.ErrorContext(r.Context(), "oidc provider discovery failed", "error", err)
		http.Redirect(w, r, "/login?oidc_error=provider_unavailable", http.StatusFound)
		return
	}

	state := randomHex(32)
	nonce := randomHex(32)
	verifier := oauth2.GenerateVerifier()
	next := safeNextPath(r.URL.Query().Get("next"))
	now := time.Now()

	s.oidc.mu.Lock()
	if len(s.oidc.states) >= oidcMaxStates {
		for k, v := range s.oidc.states {
			if !now.Before(v.expires) {
				delete(s.oidc.states, k)
			}
		}
	}
	if len(s.oidc.states) >= oidcMaxStates {
		s.oidc.mu.Unlock()
		problem(w, http.StatusTooManyRequests, "rate_limited", "Too many pending sign-in attempts")
		return
	}
	s.oidc.states[state] = oidcAuthState{
		nonce:    nonce,
		verifier: verifier,
		next:     next,
		expires:  now.Add(oidcStateTTL),
	}
	s.oidc.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookie,
		Value:    state,
		Path:     "/api/auth/oidc",
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oidcStateTTL.Seconds()),
	})

	authURL := client.oauth2.AuthCodeURL(
		state,
		oidc.Nonce(nonce),
		oauth2.S256ChallengeOption(verifier),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func clearOIDCCookie(w http.ResponseWriter, r *http.Request, name, path string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func oidcErrorRedirect(w http.ResponseWriter, r *http.Request, target, code string) {
	u := target + "?oidc_error=" + url.QueryEscape(code)
	http.Redirect(w, r, u, http.StatusFound)
}

func (s *server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if !s.config.OIDC.Enabled {
		problem(w, http.StatusNotFound, "oidc_disabled", "OIDC sign-in is not enabled")
		return
	}
	clearOIDCCookie(w, r, oidcStateCookie, "/api/auth/oidc")

	if r.URL.Query().Get("error") != "" {
		oidcErrorRedirect(w, r, "/login", "provider_error")
		return
	}

	cookie, err := r.Cookie(oidcStateCookie)
	queryState := r.URL.Query().Get("state")
	if err != nil || queryState == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(queryState)) != 1 {
		oidcErrorRedirect(w, r, "/login", "invalid_state")
		return
	}

	s.oidc.mu.Lock()
	st, ok := s.oidc.states[queryState]
	delete(s.oidc.states, queryState)
	s.oidc.mu.Unlock()
	if !ok || time.Now().After(st.expires) {
		oidcErrorRedirect(w, r, "/login", "invalid_state")
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		oidcErrorRedirect(w, r, "/login", "invalid_state")
		return
	}

	client, err := s.oidc.resolve(
		r.Context(),
		s.config.OIDC.Issuer,
		s.config.OIDC.ClientID,
		s.config.OIDC.ClientSecret,
		s.config.OIDC.RedirectURL,
		s.config.OIDC.Scopes,
	)
	if err != nil {
		slog.ErrorContext(r.Context(), "oidc provider discovery failed", "error", err)
		oidcErrorRedirect(w, r, "/login", "provider_unavailable")
		return
	}

	ctx := oidc.ClientContext(r.Context(), s.oidc.httpClient)
	oauthToken, err := client.oauth2.Exchange(ctx, code, oauth2.VerifierOption(st.verifier))
	if err != nil {
		slog.WarnContext(r.Context(), "oidc token exchange failed", "error", err)
		oidcErrorRedirect(w, r, "/login", "exchange_failed")
		return
	}

	rawIDToken, ok := oauthToken.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		oidcErrorRedirect(w, r, "/login", "invalid_token")
		return
	}
	idToken, err := client.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		slog.WarnContext(r.Context(), "oidc id_token verify failed", "error", err)
		oidcErrorRedirect(w, r, "/login", "invalid_token")
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(st.nonce)) != 1 {
		oidcErrorRedirect(w, r, "/login", "invalid_state")
		return
	}

	var claims struct {
		Subject           string `json:"sub"`
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
		Name              string `json:"name"`
	}
	if err := idToken.Claims(&claims); err != nil {
		oidcErrorRedirect(w, r, "/login", "invalid_token")
		return
	}
	if claims.Subject == "" {
		claims.Subject = idToken.Subject
	}
	if claims.Subject == "" {
		oidcErrorRedirect(w, r, "/login", "invalid_token")
		return
	}

	if claims.Email == "" || claims.PreferredUsername == "" {
		if ui, err := client.provider.UserInfo(ctx, oauth2.StaticTokenSource(oauthToken)); err == nil {
			var uiClaims struct {
				Email             string `json:"email"`
				PreferredUsername string `json:"preferred_username"`
				Name              string `json:"name"`
			}
			if err := ui.Claims(&uiClaims); err == nil {
				if claims.Email == "" {
					claims.Email = uiClaims.Email
				}
				if claims.PreferredUsername == "" {
					claims.PreferredUsername = uiClaims.PreferredUsername
				}
				if claims.Name == "" {
					claims.Name = uiClaims.Name
				}
			}
		}
	}

	issuer := strings.TrimRight(idToken.Issuer, "/")
	if issuer == "" {
		issuer = client.issuer
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	suggested := deriveOIDCUsername(claims.PreferredUsername, email, claims.Name)

	// 1. Check for an existing OIDC identity link.
	var userID int64
	var disabledAt sql.NullTime
	err = s.db.QueryRowContext(r.Context(), s.db.Rebind(`SELECT u.id, u.disabled_at
		FROM user_oidc_identities i
		JOIN users u ON u.id = i.user_id
		WHERE i.issuer = ? AND i.subject = ?`), issuer, claims.Subject).Scan(&userID, &disabledAt)
	if err == nil {
		if disabledAt.Valid {
			oidcErrorRedirect(w, r, "/login", "account_disabled")
			return
		}
		var sessionToken string
		err = s.db.InTx(r.Context(), func(tx *sql.Tx) error {
			if email != "" {
				if _, err := tx.ExecContext(r.Context(), s.db.Rebind(`UPDATE user_oidc_identities SET email = ?
					WHERE issuer = ? AND subject = ?`), email, issuer, claims.Subject); err != nil {
					return err
				}
			}
			var err error
			sessionToken, err = s.startSession(r.Context(), tx, userID, r.UserAgent())
			return err
		})
		if err != nil {
			slog.ErrorContext(r.Context(), "oidc session start failed", "error", err)
			oidcErrorRedirect(w, r, "/login", "internal")
			return
		}
		setSessionCookie(w, r, sessionToken, int(sessionTTL.Seconds()))
		http.Redirect(w, r, st.next, http.StatusFound)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		slog.ErrorContext(r.Context(), "oidc identity lookup failed", "error", err)
		oidcErrorRedirect(w, r, "/login", "internal")
		return
	}

	// 2. No existing identity: check whether initial admin setup has completed.
	var hasAdmin bool
	if err := s.db.QueryRowContext(r.Context(), "SELECT EXISTS (SELECT 1 FROM users WHERE role = 'admin')").Scan(&hasAdmin); err != nil {
		slog.ErrorContext(r.Context(), "oidc admin check failed", "error", err)
		oidcErrorRedirect(w, r, "/login", "internal")
		return
	}
	if !hasAdmin {
		if s.config.Setup.Token == "" {
			oidcErrorRedirect(w, r, "/setup", "setup_required")
			return
		}
		pendingToken := randomHex(32)
		now := time.Now()
		s.oidc.mu.Lock()
		for k, v := range s.oidc.pending {
			if !now.Before(v.expires) {
				delete(s.oidc.pending, k)
			}
		}
		s.oidc.pending[pendingToken] = oidcPendingSetup{
			issuer:            issuer,
			subject:           claims.Subject,
			email:             email,
			suggestedUsername: suggested,
			expires:           now.Add(oidcStateTTL),
		}
		s.oidc.mu.Unlock()
		http.SetCookie(w, &http.Cookie{
			Name:     oidcSetupCookie,
			Value:    pendingToken,
			Path:     "/",
			HttpOnly: true,
			Secure:   isHTTPS(r),
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int(oidcStateTTL.Seconds()),
		})
		http.Redirect(w, r, "/setup?oidc=1", http.StatusFound)
		return
	}

	// 3. Admin already exists: auto-register a standard user if enabled.
	if !s.config.OIDC.AutoRegister {
		oidcErrorRedirect(w, r, "/login", "registration_disabled")
		return
	}

	var sessionToken string
	err = s.db.InTx(r.Context(), func(tx *sql.Tx) error {
		id, err := s.createOIDCUserTx(r.Context(), tx, suggested, "user", issuer, claims.Subject, email)
		if err != nil {
			return err
		}
		sessionToken, err = s.startSession(r.Context(), tx, id, r.UserAgent())
		return err
	})
	if err != nil {
		slog.ErrorContext(r.Context(), "oidc auto-register failed", "error", err)
		oidcErrorRedirect(w, r, "/login", "internal")
		return
	}
	setSessionCookie(w, r, sessionToken, int(sessionTTL.Seconds()))
	http.Redirect(w, r, st.next, http.StatusFound)
}

func (s *server) oidcPendingSetupStatus(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(oidcSetupCookie)
	if err != nil || cookie.Value == "" {
		respond(w, http.StatusOK, map[string]any{"pending": false})
		return
	}
	s.oidc.mu.Lock()
	pending, ok := s.oidc.pending[cookie.Value]
	if ok && time.Now().After(pending.expires) {
		delete(s.oidc.pending, cookie.Value)
		ok = false
	}
	s.oidc.mu.Unlock()
	if !ok {
		respond(w, http.StatusOK, map[string]any{"pending": false})
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"pending":            true,
		"email":              pending.email,
		"suggested_username": pending.suggestedUsername,
	})
}

func (s *server) bootstrapOIDC(w http.ResponseWriter, r *http.Request) {
	if !s.config.OIDC.Enabled || s.config.Setup.Token == "" {
		problem(w, http.StatusNotFound, "oidc_disabled", "OIDC setup is not enabled")
		return
	}
	var body struct {
		SetupToken string `json:"setup_token"`
		Username   string `json:"username"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !usernamePattern.MatchString(body.Username) {
		problem(w, http.StatusBadRequest, "invalid_credentials", "Choose a valid username")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()

	if subtle.ConstantTimeCompare([]byte(body.SetupToken), []byte(s.config.Setup.Token)) != 1 {
		problem(w, http.StatusForbidden, "invalid_setup_token", "Invalid setup key")
		return
	}

	cookie, err := r.Cookie(oidcSetupCookie)
	if err != nil || cookie.Value == "" {
		problem(w, http.StatusUnauthorized, "oidc_session_expired", "OIDC sign-in session expired; sign in again")
		return
	}

	s.oidc.mu.Lock()
	pending, ok := s.oidc.pending[cookie.Value]
	if ok && time.Now().After(pending.expires) {
		delete(s.oidc.pending, cookie.Value)
		ok = false
	}
	s.oidc.mu.Unlock()
	if !ok {
		clearOIDCCookie(w, r, oidcSetupCookie, "/")
		problem(w, http.StatusUnauthorized, "oidc_session_expired", "OIDC sign-in session expired; sign in again")
		return
	}

	ctx := r.Context()
	var id int64
	var token string
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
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
		now := time.Now().UTC()
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO users
			(username, password_hash, role, created_at) VALUES (?, '', 'admin', ?)
			ON CONFLICT (username) DO NOTHING RETURNING id`),
			body.Username, now).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO user_oidc_identities
			(user_id, issuer, subject, email, created_at) VALUES (?, ?, ?, ?, ?)`),
			id, pending.issuer, pending.subject, pending.email, now); err != nil {
			return err
		}
		var err error
		token, err = s.startSession(ctx, tx, id, r.UserAgent())
		return err
	})
	if errors.Is(err, errAlreadySetup) {
		clearOIDCCookie(w, r, oidcSetupCookie, "/")
		problem(w, http.StatusConflict, "setup_complete", "An administrator already exists")
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		problem(w, http.StatusConflict, "username_conflict", "Username already exists")
		return
	}

	s.oidc.mu.Lock()
	delete(s.oidc.pending, cookie.Value)
	s.oidc.mu.Unlock()
	clearOIDCCookie(w, r, oidcSetupCookie, "/")
	s.finishLogin(w, r, id, token, http.StatusCreated, err)
}

var nonUsernameChars = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

func deriveOIDCUsername(preferred, email, name string) string {
	candidates := []string{preferred}
	if local, _, ok := strings.Cut(email, "@"); ok {
		candidates = append(candidates, local)
	}
	candidates = append(candidates, name)
	for _, raw := range candidates {
		cleaned := strings.Trim(nonUsernameChars.ReplaceAllString(strings.ToLower(strings.TrimSpace(raw)), "."), ".-_")
		if len(cleaned) > 24 {
			cleaned = strings.TrimRight(cleaned[:24], ".-_")
		}
		if usernamePattern.MatchString(cleaned) {
			return cleaned
		}
	}
	return "user"
}

func (s *server) createOIDCUserTx(ctx context.Context, tx *sql.Tx, baseUsername, role, issuer, subject, email string) (int64, error) {
	now := time.Now().UTC()
	for attempt := range 20 {
		candidate := baseUsername
		if attempt > 0 {
			suffix := fmt.Sprintf("-%d", attempt+1)
			if attempt >= 10 {
				suffix = "-" + randomHex(3)
			}
			prefix := baseUsername
			if len(prefix)+len(suffix) > 32 {
				prefix = prefix[:32-len(suffix)]
			}
			candidate = prefix + suffix
		}
		var id int64
		err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO users
			(username, password_hash, role, created_at) VALUES (?, '', ?, ?)
			ON CONFLICT (username) DO NOTHING RETURNING id`),
			candidate, role, now).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO user_oidc_identities
			(user_id, issuer, subject, email, created_at) VALUES (?, ?, ?, ?, ?)`),
			id, issuer, subject, email, now); err != nil {
			return 0, err
		}
		return id, nil
	}
	return 0, errors.New("could not allocate unique username")
}
