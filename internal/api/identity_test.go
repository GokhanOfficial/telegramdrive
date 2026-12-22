package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos/kratostest"
)

func kratosAPI(t *testing.T, database *db.DB, change func(*config.KratosConfig)) (http.Handler, *kratostest.Server) {
	t.Helper()
	server := kratostest.New(t)
	cfg := &config.Config{DataDir: t.TempDir(), Telegram: config.TelegramConfig{Backend: "fake"}, Kratos: kratosConfig(server)}
	if change != nil {
		change(&cfg.Kratos)
	}
	handler, closeAPI := New(database, cfg, nil)
	t.Cleanup(func() { _ = closeAPI() })
	return handler, server
}

type meUser struct {
	ID, Username, Role, Email string
}

func meOf(t *testing.T, handler http.Handler, cookie *http.Cookie) meUser {
	t.Helper()
	out := phase1Request(t, handler, cookie, "GET", "/api/auth/me", "", 200, "")
	var body struct{ User meUser }
	if err := json.Unmarshal(out.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.User
}

func legacyAccount(t *testing.T, database *db.DB, username, role, subject, email string) (id string) {
	t.Helper()
	now := time.Now().UTC()
	if err := database.QueryRowContext(t.Context(), database.Rebind(
		"INSERT INTO users (username,role,quota_bytes,created_at) VALUES (?,?,12345,?) RETURNING id"), username, role, now).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if subject != "" {
		phase1SQL(t, database, "INSERT INTO user_oidc_identities (user_id,issuer,subject,email,created_at) VALUES (?,'https://auth.example.com',?,?,?)",
			id, subject, email, now)
	}
	phase1SQL(t, database, `INSERT INTO nodes (uid,user_id,name,name_fold,kind,size,created_at,modified_at)
		VALUES (?,?,?,?,'dir',0,?,?)`, tokenHash(username)[:32], id, "files of "+username, "files of "+username, now, now)
	return id
}

func TestSessionStates(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		id := server.AddIdentity(testIdentity("ada", "user"))
		phase1Request(t, handler, nil, "GET", "/api/auth/me", "", 401, "unauthenticated")
		phase1Request(t, handler, &http.Cookie{Name: "ory_kratos_session", Value: "forged"}, "GET", "/api/auth/me", "", 401, "unauthenticated")

		cookie := server.SignIn(id)
		if me := meOf(t, handler, cookie); me.Username != "ada" || me.Email != "ada@example.com" || me.Role != "user" {
			t.Fatalf("me = %+v", me)
		}
		if sent := server.LastRequest().Header.Get("Cookie"); sent != "ory_kratos_session="+cookie.Value {
			t.Fatalf("Kratos got cookies %q", sent)
		}

		inactive := server.SignIn(id)
		server.Revoke(inactive)
		phase1Request(t, handler, inactive, "GET", "/api/auth/me", "", 401, "unauthenticated")
		half := server.SignIn(id)
		server.UpdateSession(half, func(s *kratostest.Session) { s.NeedsSecondFactor = true })
		phase1Request(t, handler, half, "GET", "/api/nodes/0/children", "", 401, "second_factor_required")

		// An outage must be distinguishable from being signed out.
		server.SetDown(true)
		out := phase1Request(t, handler, server.SignIn(id), "GET", "/api/auth/me", "", 503, "auth_unavailable")
		if out.Header().Get("Retry-After") == "" {
			t.Error("503 without Retry-After")
		}
		phase1Request(t, handler, cookie, "GET", "/api/auth/me", "", 200, "")
	})
}

func TestLogoutIsImmediate(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		id := server.AddIdentity(testIdentity("ada", "user"))
		cookie, other := server.SignIn(id), server.SignIn(id)
		meOf(t, handler, cookie)
		phase1Request(t, handler, cookie, "POST", "/api/auth/logout", "", 204, "")
		// Kratos still calls the session active, as it would for a moment.
		phase1Request(t, handler, cookie, "GET", "/api/auth/me", "", 401, "unauthenticated")
		meOf(t, handler, other)
	})
}

func TestAdministratorsFailClosed(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, func(k *config.KratosConfig) {
			k.AdminRole = "drive-admin"
			k.AdminEmails = "Listed@example.com, unverified@example.com"
		})
		// The former local role grants nothing.
		legacyAccount(t, database, "former", "admin", "legacy-former", "")
		for name, test := range map[string]struct {
			identity kratostest.Identity
			admin    bool
		}{
			"role":              {kratostest.Identity{Username: "a", Metadata: map[string]any{"role": "drive-admin"}}, true},
			"listed email":      {kratostest.Identity{Username: "b", Email: "listed@EXAMPLE.com", Verified: true}, true},
			"no metadata":       {kratostest.Identity{Username: "c", Email: "c@example.com", Verified: true}, false},
			"other role":        {kratostest.Identity{Username: "d", Metadata: map[string]any{"role": "admin"}}, false},
			"case differs":      {kratostest.Identity{Username: "e", Metadata: map[string]any{"role": "Drive-Admin"}}, false},
			"role list":         {kratostest.Identity{Username: "f", Metadata: map[string]any{"role": []string{"drive-admin"}}}, false},
			"empty role":        {kratostest.Identity{Username: "g", Metadata: map[string]any{"role": ""}}, false},
			"unverified listed": {kratostest.Identity{Username: "h", Email: "unverified@example.com"}, false},
			"former admin":      {kratostest.Identity{Username: "i", Metadata: map[string]any{"legacy_casdoor_id": "legacy-former"}}, false},
		} {
			cookie := server.SignIn(server.AddIdentity(test.identity))
			status, code := 403, "forbidden"
			if test.admin {
				status, code = 200, ""
			}
			t.Log(name)
			phase1Request(t, handler, cookie, "GET", "/api/admin/users", "", status, code)
		}
	})
}

func TestRoleFollowsTheIdentity(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		id := server.AddIdentity(testIdentity("ada", "admin"))
		if role := meOf(t, handler, server.SignIn(id)).Role; role != "admin" {
			t.Fatalf("role = %q", role)
		}
		server.Update(id, func(i *kratostest.Identity) { i.Metadata = nil })
		demoted := server.SignIn(id)
		phase1Request(t, handler, demoted, "GET", "/api/admin/users", "", 403, "forbidden")
		var role string
		if err := database.QueryRowContext(t.Context(), "SELECT role FROM users").Scan(&role); err != nil || role != "user" {
			t.Fatalf("stored role %q, %v", role, err)
		}
	})
}

// Each identity must find exactly the account it had before, with its data.
func TestExistingAccountsAreLinkedOnce(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		byID := legacyAccount(t, database, "by-id", "admin", "legacy-1", "old@example.com")
		byEmail := legacyAccount(t, database, "by-email", "user", "legacy-2", "Friend@Example.com")
		local := legacyAccount(t, database, "local", "user", "", "")
		legacyAccount(t, database, "twin-1", "user", "legacy-3", "twin@example.com")
		legacyAccount(t, database, "twin-2", "user", "legacy-4", "TWIN@example.com")

		signInAs := func(i kratostest.Identity) (meUser, *http.Cookie) {
			t.Helper()
			cookie := server.SignIn(server.AddIdentity(i))
			return meOf(t, handler, cookie), cookie
		}
		// The recorded ID wins over an email that belongs to someone else.
		me, cookie := signInAs(kratostest.Identity{Username: "renamed", Email: "friend@example.com", Verified: true,
			Metadata: map[string]any{"role": "admin", "legacy_casdoor_id": "legacy-1"}})
		if me.ID != byID || me.Username != "by-id" || me.Role != "admin" {
			t.Fatalf("legacy ID linked to %+v, want user %s", me, byID)
		}
		if out := phase1Request(t, handler, cookie, "GET", "/api/nodes/0/children", "", 200, ""); !strings.Contains(out.Body.String(), "files of by-id") {
			t.Fatalf("files are gone: %s", out.Body)
		}
		// Unverified addresses are only a claim.
		if me, _ := signInAs(kratostest.Identity{Username: "liar", Email: "friend@example.com"}); me.ID == byEmail || me.Username != "liar" {
			t.Fatalf("unverified email took over %+v", me)
		}
		if me, _ := signInAs(kratostest.Identity{Username: "x", Email: "FRIEND@example.com", Verified: true}); me.ID != byEmail || me.Username != "by-email" {
			t.Fatalf("verified email linked to %+v, want user %s", me, byEmail)
		}
		// The account is taken now; a second claim gets its own.
		if me, _ := signInAs(kratostest.Identity{Username: "late", Email: "friend@example.com", Verified: true,
			Metadata: map[string]any{"legacy_casdoor_id": "legacy-1"}}); me.ID == byID || me.ID == byEmail {
			t.Fatalf("linked twice: %+v", me)
		}
		// Usernames are chosen by people, so they never link.
		if me, _ := signInAs(kratostest.Identity{Username: "local", Email: "local@example.com", Verified: true}); me.ID == local || me.Username != "local-2" {
			t.Fatalf("username match took over the account: %+v", me)
		}
		ambiguous := server.SignIn(server.AddIdentity(kratostest.Identity{Username: "twin", Email: "twin@example.com", Verified: true}))
		phase1Request(t, handler, ambiguous, "GET", "/api/auth/me", "", 409, "account_link_ambiguous")

		var nodes, quotas int
		if err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM nodes").Scan(&nodes); err != nil || nodes != 5 {
			t.Fatalf("nodes = %d, %v", nodes, err)
		}
		if err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM users WHERE quota_bytes=12345").Scan(&quotas); err != nil || quotas != 5 {
			t.Fatalf("untouched accounts = %d, %v", quotas, err)
		}
	})
}

func TestParallelFirstRequestsShareOneAccount(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		linked := server.AddIdentity(kratostest.Identity{Username: "a", Metadata: map[string]any{"legacy_casdoor_id": "legacy-1"}})
		fresh := server.AddIdentity(testIdentity("fresh", "user"))
		want := legacyAccount(t, database, "old", "user", "legacy-1", "")
		var mu sync.Mutex
		ids := map[string]map[string]bool{linked: {}, fresh: {}}
		var wg sync.WaitGroup
		for identity := range ids {
			for range 8 {
				cookie := server.SignIn(identity) // separate sessions, so no shared whoami
				wg.Go(func() {
					r := httptest.NewRequest("GET", "/api/auth/me", nil)
					r.AddCookie(cookie)
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					var body struct{ User meUser }
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
						t.Errorf("first request: %d %s", w.Code, w.Body)
						return
					}
					mu.Lock()
					defer mu.Unlock()
					ids[identity][body.User.ID] = true
				})
			}
		}
		wg.Wait()
		if len(ids[linked]) != 1 || !ids[linked][want] || len(ids[fresh]) != 1 {
			t.Fatalf("accounts per identity: %v", ids)
		}
	})
}

func TestLinkUser(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		old := legacyAccount(t, database, "old", "user", "", "")
		phase1SQL(t, database, "UPDATE users SET disabled_at=? WHERE id=?", time.Now().UTC(), old)
		id := server.AddIdentity(testIdentity("ada", "user"))
		cookie := server.SignIn(id)
		if me := meOf(t, handler, cookie); me.Username != "ada" {
			t.Fatalf("new account: %+v", me)
		}
		if _, err := LinkUser(t.Context(), database, "missing", id); err == nil {
			t.Fatal("unknown user linked")
		}
		if _, err := LinkUser(t.Context(), database, "old", "not-an-id"); err == nil {
			t.Fatal("malformed identity accepted")
		}
		if previous, err := LinkUser(t.Context(), database, "old", id); err != nil || previous != "ada" {
			t.Fatalf("LinkUser = %q, %v", previous, err)
		}
		if me := meOf(t, handler, cookie); me.ID != old || me.Username != "old" {
			t.Fatalf("after linking: %+v", me)
		}
	})
}

func TestCredentialsNeedARecentSignIn(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		cookie := server.SignIn(server.AddIdentity(testIdentity("ada", "user")))
		server.UpdateSession(cookie, func(s *kratostest.Session) { s.AuthenticatedAt = time.Now().Add(-time.Hour) })
		for _, path := range []string{"/api/auth/app-passwords", "/api/auth/s3-credentials"} {
			phase1Request(t, handler, cookie, "POST", path, `{"label":"rclone"}`, 403, "reauthentication_required")
		}
		phase1Request(t, handler, cookie, "GET", "/api/auth/app-passwords", "", 200, "")
		// Signing in again counts at once, despite the cached session.
		server.UpdateSession(cookie, func(s *kratostest.Session) { s.AuthenticatedAt = time.Now() })
		phase1Request(t, handler, cookie, "POST", "/api/auth/app-passwords", `{"label":"rclone"}`, 201, "")
	})
}

func TestCrossOriginMutationsAreRefused(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		cookie := server.SignIn(server.AddIdentity(testIdentity("ada", "admin")))
		for name, test := range map[string]struct {
			header, value string
			status        int
		}{
			"other site":     {"Origin", "https://evil.example.com", 403},
			"opaque origin":  {"Origin", "null", 403},
			"sibling domain": {"Sec-Fetch-Site", "same-site", 403},
			"same origin":    {"Origin", "https://drive.example.com", 201},
		} {
			r := httptest.NewRequest("POST", "https://drive.example.com/api/admin/invites", strings.NewReader(`{"expires_in_hours":4}`))
			r.Header.Set("X-TGD-CSRF", "1")
			r.Header.Set(test.header, test.value)
			r.AddCookie(cookie)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != test.status {
				t.Errorf("%s: got %d %s, want %d", name, w.Code, w.Body, test.status)
			}
		}
	})
}

func TestInvitations(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, nil)
		admin := server.SignIn(server.AddIdentity(testIdentity("owner", "admin")))
		issue := func() string {
			t.Helper()
			var issued invite
			out := phase1Request(t, handler, admin, "POST", "/api/admin/invites", `{"expires_in_hours":4}`, 201, "")
			if err := json.Unmarshal(out.Body.Bytes(), &issued); err != nil || issued.URL == "" {
				t.Fatalf("invitation: %s", out.Body)
			}
			return "/api/invites/" + strings.TrimPrefix(issued.URL, "/invite/")
		}
		path := issue()
		phase1Request(t, handler, nil, "GET", path, "", 200, "")
		// A refused registration leaves the link usable.
		for body, code := range map[string]string{
			`{"email":"new@example.com","username":"new","password":"breached"}`:           "invalid_password",
			`{"email":"nope","username":"new","password":"a long password"}`:               "invalid_email",
			`{"email":"new@example.com","username":"bad name","password":"long password"}`: "invalid_user",
		} {
			phase1Request(t, handler, nil, "POST", path+"/accept", body, 400, code)
		}
		phase1Request(t, handler, nil, "POST", path+"/accept", `{"email":"owner@example.com","username":"new","password":"a long password"}`, 409, "username_conflict")
		const newcomer = `{"email":"new@example.com","username":"new","password":"a long password"}`
		phase1Request(t, handler, nil, "POST", path+"/accept", newcomer, 201, "")
		phase1Request(t, handler, nil, "POST", path+"/accept", `{"email":"two@example.com","username":"two","password":"a long password"}`, 404, "not_found")

		// The new identity signs in through the proxied Kratos.
		login := httptest.NewRequest("POST", "/_auth/self-service/login?flow=flow-1", strings.NewReader(`{"identifier":"new","password":"a long password"}`))
		login.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, login)
		if out.Code != 200 || len(out.Result().Cookies()) != 1 {
			t.Fatalf("sign in after registration: %d %s", out.Code, out.Body)
		}
		cookie := out.Result().Cookies()[0]
		if me := meOf(t, handler, cookie); me.Username != "new" || me.Role != "user" {
			t.Fatalf("invited user = %+v", me)
		}

		// Somebody with an account accepts as they are.
		path = issue()
		phase1Request(t, handler, cookie, "POST", path+"/accept", "", 204, "")
		phase1Request(t, handler, cookie, "POST", path+"/accept", "", 404, "not_found")
	})
}

func TestInvitationsWithCentralKratosNeedASession(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, server := kratosAPI(t, database, func(k *config.KratosConfig) { k.PublicURL = "https://id.example.com" })
		admin := server.SignIn(server.AddIdentity(testIdentity("owner", "admin")))
		var issued invite
		out := phase1Request(t, handler, admin, "POST", "/api/admin/invites", `{"expires_in_hours":4}`, 201, "")
		if err := json.Unmarshal(out.Body.Bytes(), &issued); err != nil {
			t.Fatal(err)
		}
		phase1Request(t, handler, nil, "POST", "/api/invites/"+strings.TrimPrefix(issued.URL, "/invite/")+"/accept",
			`{"email":"new@example.com","username":"new","password":"a long password"}`, 401, "unauthenticated")
		if out := phase1Request(t, handler, nil, "GET", "/api/auth/config", "", 200, ""); !strings.Contains(out.Body.String(), `"kratos_public_url":"https://id.example.com"`) ||
			!strings.Contains(out.Body.String(), `"invite_signup":false`) {
			t.Fatalf("config = %s", out.Body)
		}
		// Nothing is proxied when browsers talk to Kratos directly.
		r := httptest.NewRequest("GET", "/_auth/sessions/whoami", nil)
		w := httptest.NewRecorder()
		calls := server.WhoamiCalls()
		handler.ServeHTTP(w, r)
		if w.Code != 404 || server.WhoamiCalls() != calls {
			t.Fatalf("proxied anyway: %d", w.Code)
		}
	})
}

func TestKratosProxy(t *testing.T) {
	database, err := db.Open(t.Context(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	handler, server := kratosAPI(t, database, nil)
	server.AddIdentity(kratostest.Identity{Username: "ada", Password: "right"})
	call := func(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if method == "POST" {
			r.Header.Set("Content-Type", "application/json")
		}
		for name, value := range header {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	w := call("GET", "/_auth/self-service/login/browser?refresh=true", "", map[string]string{
		"Cookie": "other=secret; csrf_token_abc=1; ory_kratos_session=s", "X-Forwarded-Proto": "https"})
	got := server.LastRequest()
	if w.Code != 200 || w.Header().Get("Set-Cookie") == "" || got.URL.String() != "/self-service/login/browser?refresh=true" {
		t.Fatalf("login flow: %d, forwarded as %s", w.Code, got.URL)
	}
	if got.Header.Get("Cookie") != "csrf_token_abc=1; ory_kratos_session=s" || got.Header.Get("X-Forwarded-Proto") != "https" || got.Header.Get("X-Forwarded-Host") != "example.com" {
		t.Fatalf("forwarded headers: %v", got.Header)
	}

	for _, blocked := range [][2]string{
		{"GET", "/_auth/admin/identities"}, {"POST", "/_auth/admin/identities"}, {"GET", "/_auth/identities"},
		{"GET", "/_auth/self-service/registration/browser"}, {"GET", "/_auth/self-service/registration/api"}, {"POST", "/_auth/self-service/registration"},
		{"GET", "/_auth/self-service/recovery/browser"}, {"GET", "/_auth/self-service/login/api"},
		{"GET", "/_auth/self-service/login/browser/../../../admin/identities"}, {"GET", "/_auth/%2e%2e/admin/identities"},
		{"PUT", "/_auth/self-service/settings"}, {"DELETE", "/_auth/sessions/../admin"}, {"GET", "/_auth/"},
	} {
		if w := call(blocked[0], blocked[1], "{}", nil); w.Code < 300 || w.Code == 502 || w.Code == 503 {
			t.Errorf("%s %s = %d", blocked[0], blocked[1], w.Code)
		}
		if last := server.LastRequest().URL.Path; last != "/self-service/login/browser" {
			t.Fatalf("%s %s reached Kratos as %s", blocked[0], blocked[1], last)
		}
	}

	const login = "/_auth/self-service/login?flow=f"
	if w := call("POST", login, "identifier=ada", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}); w.Code != 415 {
		t.Errorf("form post = %d", w.Code)
	}
	if w := call("POST", login, `{}`, map[string]string{"Origin": "https://evil.example.org"}); w.Code != 403 {
		t.Errorf("cross-origin post = %d", w.Code)
	}
	if w := call("POST", login, `{"identifier":"`+strings.Repeat("a", kratosProxyMaxBody)+`"}`, nil); w.Code != 413 {
		t.Errorf("large post = %d", w.Code)
	}
	statuses := map[int]int{}
	for range 20 {
		statuses[call("POST", login, `{"identifier":"ada","password":"wrong"}`, nil).Code]++
	}
	if statuses[400] == 0 || statuses[429] < 8 || len(statuses) != 2 {
		t.Errorf("20 guesses answered %v", statuses)
	}

	server.SetDown(true)
	if w := call("GET", "/_auth/sessions/whoami", "", nil); w.Code != 502 {
		t.Errorf("failing Kratos = %d", w.Code)
	}
	server.Close()
	if w := call("GET", "/_auth/sessions/whoami", "", nil); w.Code != 503 || !strings.Contains(w.Body.String(), "auth_unavailable") {
		t.Errorf("unreachable Kratos = %d %s", w.Code, w.Body)
	}
}

func TestDeriveUsername(t *testing.T) {
	for _, test := range [][4]string{
		{"ada", "x@example.com", "X", "ada"},
		{"", "Ada.L+tag@example.com", "", "ada.l.tag"},
		{"", "", "Ada Lovelace", "ada.lovelace"},
		{"", "", "", "user"},
		{strings.Repeat("a", 40), "", "", strings.Repeat("a", 32)},
	} {
		if got := deriveUsername(test[0], test[1], test[2]); got != test[3] {
			t.Errorf("deriveUsername(%q, %q, %q) = %q", test[0], test[1], test[2], got)
		}
	}
}
