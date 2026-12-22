package api

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos/kratostest"
)

// sharedKratos signs people in for the tests that are about something else.
// Tests that change its state start their own with kratostest.New.
var sharedKratos = sync.OnceValue(kratostest.Start)

func kratosConfig(server *kratostest.Server) config.KratosConfig {
	return config.KratosConfig{PublicURL: "/_auth", InternalURL: server.URL, AdminRole: "admin"}
}

func testKratos() config.KratosConfig { return kratosConfig(sharedKratos()) }

func testIdentity(username, role string) kratostest.Identity {
	hash := fnv.New64a()
	hash.Write([]byte(username + "/" + role))
	return kratostest.Identity{ID: fmt.Sprintf("20000000-0000-4000-8000-%012x", hash.Sum64()&0xffffffffffff),
		Username: username, Email: username + "@example.com", Verified: true, Metadata: map[string]any{"role": role}}
}

// signIn opens a new session for username and makes sure the drive has the
// account, so user IDs follow the order of the first sign-ins.
func signIn(t testing.TB, handler http.Handler, username, role string) *http.Cookie {
	t.Helper()
	cookie := sharedKratos().SignIn(sharedKratos().AddIdentity(testIdentity(username, role)))
	r := httptest.NewRequest("GET", "/api/auth/me", nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("sign in as %s: got %d: %s", username, w.Code, w.Body)
	}
	return cookie
}
