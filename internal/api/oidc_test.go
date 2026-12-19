package api

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

type fakeOIDCProvider struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	kid    string

	// Set before each authorize/callback round-trip.
	nextSub       string
	nextEmail     string
	nextUsername  string
	lastNonce     string
	lastChallenge string
}

func newFakeOIDCProvider(t *testing.T) *fakeOIDCProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	p := &fakeOIDCProvider{key: key, kid: "test-key-1"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.server.URL,
			"authorization_endpoint":                p.server.URL + "/authorize",
			"token_endpoint":                        p.server.URL + "/token",
			"jwks_uri":                              p.server.URL + "/jwks",
			"userinfo_endpoint":                     p.server.URL + "/userinfo",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"kid": p.kid,
				"use": "sig",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(p.key.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(p.key.E)).Bytes()),
			}},
		})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		verifier := r.FormValue("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if p.lastChallenge != "" && gotChallenge != p.lastChallenge {
			http.Error(w, "pkce mismatch", http.StatusBadRequest)
			return
		}
		now := time.Now().Unix()
		idToken := p.signJWT(t, map[string]any{
			"iss":                p.server.URL,
			"sub":                p.nextSub,
			"aud":                "test-client",
			"exp":                now + 300,
			"iat":                now,
			"nonce":              p.lastNonce,
			"email":              p.nextEmail,
			"preferred_username": p.nextUsername,
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "fake-access-token",
			"token_type":   "Bearer",
			"expires_in":   300,
			"id_token":     idToken,
		})
	})
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeOIDCProvider) signJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	headerJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": p.kid})
	claimsJSON, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func oidcRoundTrip(t *testing.T, handler http.Handler, idp *fakeOIDCProvider, next string) *httptest.ResponseRecorder {
	t.Helper()
	loginURL := "/api/auth/oidc/login"
	if next != "" {
		loginURL += "?next=" + url.QueryEscape(next)
	}
	start := httptest.NewRecorder()
	handler.ServeHTTP(start, httptest.NewRequest("GET", loginURL, nil))
	if start.Code != http.StatusFound {
		t.Fatalf("oidc login: got %d, want 302: %s", start.Code, start.Body)
	}
	loc, err := url.Parse(start.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse authorize redirect: %v", err)
	}
	q := loc.Query()
	idp.lastNonce = q.Get("nonce")
	idp.lastChallenge = q.Get("code_challenge")
	state := q.Get("state")

	cbReq := httptest.NewRequest("GET", "/api/auth/oidc/callback?code=fake-code&state="+url.QueryEscape(state), nil)
	for _, c := range start.Result().Cookies() {
		cbReq.AddCookie(c)
	}
	cb := httptest.NewRecorder()
	handler.ServeHTTP(cb, cbReq)
	return cb
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name && c.MaxAge >= 0 && c.Value != "" {
			return c
		}
	}
	return nil
}

func TestOIDCDisabled(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, closeStorage := New(database, &config.Config{
			Crypto:   config.CryptoConfig{KeyFile: filepath.Join(t.TempDir(), "master.key")},
			DataDir:  t.TempDir(),
			Telegram: config.TelegramConfig{Backend: "fake"},
		}, nil)
		defer closeStorage()

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/api/auth/providers", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"enabled":false`) || !strings.Contains(rec.Body.String(), `"password":true`) {
			t.Fatalf("unexpected providers response (%d): %s", rec.Code, rec.Body)
		}

		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/api/auth/oidc/login", nil))
		if rec.Code != 404 {
			t.Fatalf("expected 404 when OIDC disabled, got %d", rec.Code)
		}
	})
}

func TestOIDCSetupBootstrapAutoRegisterAndManualLink(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		idp := newFakeOIDCProvider(t)
		cfg := &config.Config{
			Crypto:   config.CryptoConfig{KeyFile: filepath.Join(t.TempDir(), "master.key")},
			DataDir:  t.TempDir(),
			Telegram: config.TelegramConfig{Backend: "fake"},
			OIDC: config.OIDCConfig{
				Enabled:      true,
				Issuer:       idp.server.URL,
				ClientID:     "test-client",
				ClientSecret: "test-secret",
				RedirectURL:  "https://drive.example.com/api/auth/oidc/callback",
				DisplayName:  "Casdoor",
				Scopes:       "openid profile email",
				AutoRegister: true,
			},
			Setup: config.SetupConfig{Token: "initial-setup-key"},
		}
		handler, closeStorage := New(database, cfg, nil)
		defer closeStorage()

		// 1. Providers endpoint advertises OIDC + password + setup token.
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/api/auth/providers", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"display_name":"Casdoor"`) || !strings.Contains(rec.Body.String(), `"setup_token_configured":true`) {
			t.Fatalf("unexpected providers response (%d): %s", rec.Code, rec.Body)
		}

		// 2. First OIDC user on empty instance is sent to /setup?oidc=1 to enter setup key.
		idp.nextSub = "sub-admin-1"
		idp.nextEmail = "admin@example.com"
		idp.nextUsername = "admin"
		cb := oidcRoundTrip(t, handler, idp, "/files")
		if cb.Code != http.StatusFound || cb.Header().Get("Location") != "/setup?oidc=1" {
			t.Fatalf("expected redirect to /setup?oidc=1, got %d %q", cb.Code, cb.Header().Get("Location"))
		}
		setupCookie := findCookie(cb.Result().Cookies(), oidcSetupCookie)
		if setupCookie == nil {
			t.Fatalf("missing %s cookie", oidcSetupCookie)
		}

		// Pending status returns email and suggested username.
		pendingReq := httptest.NewRequest("GET", "/api/setup/oidc-pending", nil)
		pendingReq.AddCookie(setupCookie)
		pendingRec := httptest.NewRecorder()
		handler.ServeHTTP(pendingRec, pendingReq)
		if pendingRec.Code != 200 || !strings.Contains(pendingRec.Body.String(), `"email":"admin@example.com"`) {
			t.Fatalf("unexpected pending status (%d): %s", pendingRec.Code, pendingRec.Body)
		}

		// Wrong setup key is rejected.
		wrongReq := httptest.NewRequest("POST", "/api/setup/oidc-admin", strings.NewReader(`{"setup_token":"wrong","username":"admin"}`))
		wrongReq.Header.Set("X-TGD-CSRF", "1")
		wrongReq.AddCookie(setupCookie)
		wrongRec := httptest.NewRecorder()
		handler.ServeHTTP(wrongRec, wrongReq)
		if wrongRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for wrong setup key, got %d: %s", wrongRec.Code, wrongRec.Body)
		}

		// Correct setup key creates admin and starts session.
		okReq := httptest.NewRequest("POST", "/api/setup/oidc-admin", strings.NewReader(`{"setup_token":"initial-setup-key","username":"admin"}`))
		okReq.Header.Set("X-TGD-CSRF", "1")
		okReq.AddCookie(setupCookie)
		okRec := httptest.NewRecorder()
		handler.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusCreated || !strings.Contains(okRec.Body.String(), `"role":"admin"`) {
			t.Fatalf("expected 201 admin, got %d: %s", okRec.Code, okRec.Body)
		}
		adminCookie := findCookie(okRec.Result().Cookies(), sessionCookie)
		if adminCookie == nil {
			t.Fatalf("missing session cookie after OIDC admin bootstrap")
		}

		// 3. Returning OIDC admin signs straight into /files.
		cb = oidcRoundTrip(t, handler, idp, "/settings")
		if cb.Code != http.StatusFound || cb.Header().Get("Location") != "/settings" {
			t.Fatalf("returning admin redirect: got %d %q", cb.Code, cb.Header().Get("Location"))
		}
		if findCookie(cb.Result().Cookies(), sessionCookie) == nil {
			t.Fatalf("missing session cookie for returning admin")
		}

		// 4. Another OIDC user auto-registers as a regular user.
		idp.nextSub = "sub-user-2"
		idp.nextEmail = "alice@example.com"
		idp.nextUsername = "alice"
		cb = oidcRoundTrip(t, handler, idp, "/files")
		if cb.Code != http.StatusFound || cb.Header().Get("Location") != "/files" {
			t.Fatalf("auto-register redirect: got %d %q", cb.Code, cb.Header().Get("Location"))
		}
		aliceCookie := findCookie(cb.Result().Cookies(), sessionCookie)
		if aliceCookie == nil {
			t.Fatalf("missing session cookie for auto-registered user")
		}
		meReq := httptest.NewRequest("GET", "/api/auth/me", nil)
		meReq.AddCookie(aliceCookie)
		meRec := httptest.NewRecorder()
		handler.ServeHTTP(meRec, meReq)
		if meRec.Code != 200 || !strings.Contains(meRec.Body.String(), `"username":"alice"`) || !strings.Contains(meRec.Body.String(), `"role":"user"`) {
			t.Fatalf("unexpected alice /me (%d): %s", meRec.Code, meRec.Body)
		}

		// 5. Password login against an OIDC-only user (empty password_hash) is rejected.
		pwReq := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{"username":"alice","password":""}`))
		pwReq.Header.Set("X-TGD-CSRF", "1")
		pwRec := httptest.NewRecorder()
		handler.ServeHTTP(pwRec, pwReq)
		if pwRec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for password login on OIDC-only user, got %d", pwRec.Code)
		}

		// 6. State mismatch is rejected cleanly.
		badCB := httptest.NewRecorder()
		handler.ServeHTTP(badCB, httptest.NewRequest("GET", "/api/auth/oidc/callback?code=x&state=bogus", nil))
		if badCB.Code != http.StatusFound || badCB.Header().Get("Location") != "/login?oidc_error=invalid_state" {
			t.Fatalf("expected invalid_state redirect, got %d %q", badCB.Code, badCB.Header().Get("Location"))
		}
	})
}

func TestOIDCManualLinkAndDisablePasswordLogin(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		idp := newFakeOIDCProvider(t)
		cfg := &config.Config{
			Crypto:   config.CryptoConfig{KeyFile: filepath.Join(t.TempDir(), "master.key")},
			DataDir:  t.TempDir(),
			Telegram: config.TelegramConfig{Backend: "fake"},
			OIDC: config.OIDCConfig{
				Enabled:              true,
				Issuer:               idp.server.URL,
				ClientID:             "test-client",
				ClientSecret:         "test-secret",
				RedirectURL:          "https://drive.example.com/api/auth/oidc/callback",
				DisplayName:          "Casdoor",
				AutoRegister:         false,
				DisablePasswordLogin: true,
			},
		}
		handler, closeStorage := New(database, cfg, nil)
		defer closeStorage()

		// Seed an existing local admin account before linking an OIDC identity.
		now := time.Now().UTC()
		var adminID int64
		if err := database.QueryRowContext(t.Context(), database.Rebind(`INSERT INTO users
			(username, password_hash, role, created_at) VALUES ('admin', ?, 'admin', ?) RETURNING id`),
			hashPassword("existing-strong-password"), now).Scan(&adminID); err != nil {
			t.Fatalf("seed admin: %v", err)
		}
		// One-time manual DB link to OIDC identity.
		if _, err := database.ExecContext(t.Context(), database.Rebind(`INSERT INTO user_oidc_identities
			(user_id, issuer, subject, email, created_at) VALUES (?, ?, 'oidc-admin-sub', 'admin@example.com', ?)`),
			adminID, idp.server.URL, now); err != nil {
			t.Fatalf("link oidc identity: %v", err)
		}

		// Password login is disabled.
		pwReq := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{"username":"admin","password":"existing-strong-password"}`))
		pwReq.Header.Set("X-TGD-CSRF", "1")
		pwRec := httptest.NewRecorder()
		handler.ServeHTTP(pwRec, pwReq)
		if pwRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when password login disabled, got %d: %s", pwRec.Code, pwRec.Body)
		}

		// Linked admin signs in via OIDC and lands on existing admin account.
		idp.nextSub = "oidc-admin-sub"
		idp.nextEmail = "admin@example.com"
		idp.nextUsername = "admin"
		cb := oidcRoundTrip(t, handler, idp, "/files")
		if cb.Code != http.StatusFound || cb.Header().Get("Location") != "/files" {
			t.Fatalf("linked admin redirect: got %d %q", cb.Code, cb.Header().Get("Location"))
		}
		meReq := httptest.NewRequest("GET", "/api/auth/me", nil)
		meReq.AddCookie(findCookie(cb.Result().Cookies(), sessionCookie))
		meRec := httptest.NewRecorder()
		handler.ServeHTTP(meRec, meReq)
		if meRec.Code != 200 || !strings.Contains(meRec.Body.String(), `"username":"admin"`) || !strings.Contains(meRec.Body.String(), `"role":"admin"`) {
			t.Fatalf("unexpected linked admin /me (%d): %s", meRec.Code, meRec.Body)
		}

		// Unknown OIDC user is rejected when auto-register is false.
		idp.nextSub = "stranger-sub"
		idp.nextEmail = "stranger@example.com"
		idp.nextUsername = "stranger"
		cb = oidcRoundTrip(t, handler, idp, "/files")
		if cb.Code != http.StatusFound || cb.Header().Get("Location") != "/login?oidc_error=registration_disabled" {
			t.Fatalf("expected registration_disabled redirect, got %d %q", cb.Code, cb.Header().Get("Location"))
		}
	})
}
