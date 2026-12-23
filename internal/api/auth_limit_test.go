package api

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// signInAttempts returns a function that posts one wrong password from an
// address behind the reverse proxy and reports the status.
func signInAttempts(t *testing.T) func(address string) int {
	t.Helper()
	database, err := db.Open(t.Context(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	handler, _ := kratosAPI(t, database, nil)
	return func(address string) int {
		r := httptest.NewRequest("POST", "/_auth/self-service/login?flow=f", strings.NewReader(`{"identifier":"ada","password":"wrong"}`))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = "10.0.0.2:1"
		r.Header.Set("X-Real-IP", address)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
}

func TestSignInLimitCoversAnIPv6Network(t *testing.T) {
	attempt := signInAttempts(t)
	for i := range attemptLimit {
		if got := attempt(fmt.Sprintf("2001:db8:0:1::%x", i+1)); got != 400 {
			t.Fatalf("guess %d = %d", i+1, got)
		}
	}
	if got := attempt("2001:db8:0:1:ffff::1"); got != 429 {
		t.Errorf("another address of the exhausted /64 = %d, want 429", got)
	}
	if got := attempt("2001:db8:0:2::1"); got != 400 {
		t.Errorf("the next /64 = %d, want 400", got)
	}
	// IPv4 clients stay separate, however the proxy writes them.
	for range attemptLimit {
		attempt("::ffff:192.0.2.1")
	}
	if got := attempt("192.0.2.1"); got != 429 {
		t.Errorf("exhausted IPv4 address = %d, want 429", got)
	}
	if got := attempt("192.0.2.2"); got != 400 {
		t.Errorf("neighbouring IPv4 address = %d, want 400", got)
	}
}

// Somebody with many networks can fill the limiter's table. Others must still
// be able to sign in, and the flood must not hand out new guesses to a client
// that used up its own.
func TestSignInLimitSurvivesAFlood(t *testing.T) {
	attempt := signInAttempts(t)
	for range attemptLimit {
		attempt("203.0.113.7")
	}
	attempt("198.51.100.4")
	attempt("198.51.100.4")
	for i := range attemptMaxKeys + 100 {
		if got := attempt(fmt.Sprintf("2001:db8:1:%x::1", i)); got != 400 {
			t.Fatalf("network %d = %d, want 400", i, got)
		}
	}
	if got := attempt("198.51.100.99"); got != 400 {
		t.Errorf("new client during the flood = %d, want 400", got)
	}
	if got := attempt("203.0.113.7"); got != 429 {
		t.Errorf("the flood reset an exhausted client: %d, want 429", got)
	}
	for range attemptLimit - 2 {
		attempt("198.51.100.4")
	}
	if got := attempt("198.51.100.4"); got != 429 {
		t.Errorf("the flood reset the count of a known client: %d, want 429", got)
	}
}

func TestAttemptLimiterWindowAndSize(t *testing.T) {
	var l attemptLimiter
	now := time.Now()
	for i := range attemptMaxKeys {
		for range attemptLimit {
			if !l.admit(fmt.Sprint(i), now) {
				t.Fatal("refused within the limit")
			}
		}
	}
	// Even with every key exhausted a new one gets in, for the oldest one.
	if !l.admit("new", now) || l.admit("1", now) || len(l.entries) != attemptMaxKeys {
		t.Fatalf("full table: %d keys", len(l.entries))
	}
	later := now.Add(attemptWindow)
	if l.admit("1", later.Add(-1)) || !l.admit("1", later) {
		t.Fatal("the window did not end after a minute")
	}
	if len(l.entries) != 1 || l.byAge.Len() != 1 {
		t.Fatalf("%d expired keys retained", len(l.entries)-1)
	}
}
