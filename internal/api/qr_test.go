package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

func TestAdminQRLogin(t *testing.T) {
	dbtest.ForEachDialect(t, testAdminQRLogin)
}

func testAdminQRLogin(t *testing.T, database *db.DB) {
	dir := t.TempDir()
	scan := make(chan struct{})
	stopped := make(chan struct{}, 4)
	var key [256]byte
	key[0] = 42
	raw, err := gotd.ToGotd(session.Data{DC: 2, Addr: "149.154.167.51", Port: 443, AuthKey: key})
	if err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, show func(string, time.Time), password func(context.Context, bool) (string, error)) (tg.SelfInfo, []byte, error) {
		defer func() { stopped <- struct{}{} }()
		show("tg://login?token=test", time.Now().Add(time.Minute))
		select {
		case <-ctx.Done():
			return tg.SelfInfo{}, nil, ctx.Err()
		case <-scan:
		}
		for invalid := false; ; invalid = true {
			value, err := password(ctx, invalid)
			if err != nil {
				return tg.SelfInfo{}, nil, err
			}
			if value == "test-password" {
				return tg.SelfInfo{ID: 999, Username: "premium", Premium: true}, bytes.Clone(raw), nil
			}
		}
	}
	handler, closeAPI := newAPI(database, &config.Config{DataDir: dir, Telegram: config.TelegramConfig{Backend: "fake"}}, nil, run)
	t.Cleanup(func() { _ = closeAPI() })
	call := func(method, path, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-TGD-CSRF", "1")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, out.Code, want, out.Body)
		}
		return out
	}
	const credentials = `{"username":"owner","password":"long-test-password"}`
	owner := call("POST", "/api/setup/admin", credentials, nil, 201).Result().Cookies()[0]
	other := call("POST", "/api/auth/login", credentials, nil, 200).Result().Cookies()[0]
	call("POST", "/api/admin/users", `{"username":"friend","password":"other-long-password","role":"user"}`, owner, 201)
	friend := call("POST", "/api/auth/login", `{"username":"friend","password":"other-long-password"}`, nil, 200).Result().Cookies()[0]
	const base = "/api/admin/accounts/qr"
	call("POST", base, "{}", nil, 401)
	call("POST", base, "{}", friend, 403)
	start := func() string {
		t.Helper()
		out := call("POST", base, `{"label":"Local test"}`, owner, 201)
		var result struct{ ID string }
		if json.Unmarshal(out.Body.Bytes(), &result) != nil || result.ID == "" {
			t.Fatalf("missing attempt ID: %s", out.Body)
		}
		return base + "/" + result.ID
	}
	wait := func(path, field string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			result := call("GET", path, "", owner, 200)
			if strings.Contains(result.Body.String(), field) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing %s: %s", field, result.Body)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitStopped := func() {
		t.Helper()
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("QR connection did not stop")
		}
	}
	path := start()
	wait(path, `"url":"tg://login?token=test"`)
	call("GET", path, "", other, 404)
	call("POST", path, `{"password":"guess"}`, other, 404)
	call("DELETE", path, "", other, 404)
	call("POST", path, "{}", owner, 409)
	call("DELETE", path, "", owner, 204)
	waitStopped()
	call("GET", path, "", owner, 404)

	path = start()
	close(scan)
	wait(path, `"step":"password"`)
	call("POST", path, `{"password":"wrong"}`, owner, 202)
	wait(path, `"invalid_password":true`)
	call("POST", path, `{"password":"test-password"}`, owner, 202)
	wait(path, `"step":"ready"`)
	var count int
	if err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM accounts").Scan(&count); err != nil || count != 0 {
		t.Fatalf("account persisted before completion: count %d, error %v", count, err)
	}
	out := call("POST", path, "{}", owner, 201)
	if !strings.Contains(out.Body.String(), "Local test") || strings.Contains(out.Body.String(), "session_enc") {
		t.Fatalf("unexpected account response: %s", out.Body)
	}
	call("POST", path, "{}", owner, 404)
	waitStopped()

	path = start()
	wait(path, `"step":"password"`)
	call("POST", "/api/auth/logout", "", owner, 204)
	waitStopped()
	call("GET", path, "", owner, 401)
	call("GET", path, "", other, 404)
}
