package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

type stubAdminStorage struct {
	*fake.Storage
	mu     sync.Mutex
	admins map[tg.AccountID]map[int64]bool
	titles map[int64]string
}

func (s *stubAdminStorage) setAdmin(acct tg.AccountID, channel int64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.admins == nil {
		s.admins = make(map[tg.AccountID]map[int64]bool)
	}
	if s.admins[acct] == nil {
		s.admins[acct] = make(map[int64]bool)
	}
	s.admins[acct][channel] = ok
}

func (s *stubAdminStorage) ChannelAdmin(_ context.Context, acct tg.AccountID, channel int64) (string, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.admins[acct][channel] {
		return "", 0, tg.ErrForbidden
	}
	title := s.titles[channel]
	if title == "" {
		title = "storage-channel"
	}
	return title, channel * 10, nil
}

func TestChannelAccessCheckAndReporting(t *testing.T) {
	dbtest.ForEachDialect(t, testChannelAccessCheckAndReporting)
}

func testChannelAccessCheckAndReporting(t *testing.T, database *db.DB) {
	dir := t.TempDir()
	base := fake.New(fake.Options{})
	stub := &stubAdminStorage{
		Storage: base,
		titles:  map[int64]string{555: "Storage Vault"},
	}

	handler, closeAPI := newAPI(database, &config.Config{DataDir: dir, Telegram: config.TelegramConfig{Backend: "fake"}}, nil, nil)
	t.Cleanup(func() { _ = closeAPI() })
	call := func(h http.Handler, method, path, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-TGD-CSRF", "1")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: status %d want %d body %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec
	}

	// Bootstrap admin user and encryption.
	rec := call(handler, "POST", "/api/setup/admin", `{"username":"admin","password":"correct horse battery"}`, nil, 201)
	var adminCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "tgd_session" {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing admin session cookie")
	}
	call(handler, "POST", "/api/setup/encryption", `{"passphrase":null}`, adminCookie, 200)

	// Add two bots with usernames directly in DB so we control exact usernames.
	var bot1ID, bot4ID int64
	if err := database.QueryRowContext(context.Background(), database.Rebind(`INSERT INTO accounts
		(kind, label, session_enc, is_premium, telegram_id, telegram_username, created_at, credential_fingerprint)
		VALUES ('bot', 'storage-bot-1', ?, FALSE, 1001, 'StorageBot1', CURRENT_TIMESTAMP, 'fp-bot-1') RETURNING id`),
		[]byte("x")).Scan(&bot1ID); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(context.Background(), database.Rebind(`INSERT INTO accounts
		(kind, label, session_enc, is_premium, telegram_id, telegram_username, created_at, credential_fingerprint)
		VALUES ('bot', 'storage-bot-4', ?, FALSE, 1004, 'StorageBot4', CURRENT_TIMESTAMP, 'fp-bot-4') RETURNING id`),
		[]byte("x")).Scan(&bot4ID); err != nil {
		t.Fatal(err)
	}

	// Only bot1 is an admin in channel 555 initially; bot4 was forgotten!
	stub.setAdmin(tg.AccountID(bot1ID), 555, true)
	stub.setAdmin(tg.AccountID(bot4ID), 555, false)

	// Insert channel 555 with only bot1 granted (matching what provisionChannel does).
	var chID int64
	if err := database.QueryRowContext(context.Background(), database.Rebind(`INSERT INTO channels
		(telegram_id, title, owner_user_id, active, created_at) VALUES (555, 'Storage Vault', 1, TRUE, CURRENT_TIMESTAMP) RETURNING id`)).Scan(&chID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(context.Background(), database.Rebind(`INSERT INTO account_channels
		(account_id, channel_id, access_hash, is_admin) VALUES (?, ?, 5550, TRUE)`), bot1ID, chID); err != nil {
		t.Fatal(err)
	}

	// 1) GET /api/accounts reports usernames and channel access counts.
	var userAccts struct {
		Accounts []accountStatus `json:"accounts"`
	}
	rec = call(handler, "GET", "/api/accounts", "", adminCookie, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &userAccts); err != nil {
		t.Fatal(err)
	}
	if len(userAccts.Accounts) != 2 {
		t.Fatalf("got %d accounts, want 2", len(userAccts.Accounts))
	}
	if userAccts.Accounts[0].Username == nil || *userAccts.Accounts[0].Username != "StorageBot1" {
		t.Fatalf("bot1 username = %v, want StorageBot1", userAccts.Accounts[0].Username)
	}
	if userAccts.Accounts[0].ChannelsAccessible != 1 || userAccts.Accounts[0].ChannelsTotal != 1 {
		t.Fatalf("bot1 channels = %d/%d, want 1/1", userAccts.Accounts[0].ChannelsAccessible, userAccts.Accounts[0].ChannelsTotal)
	}
	if userAccts.Accounts[1].Username == nil || *userAccts.Accounts[1].Username != "StorageBot4" {
		t.Fatalf("bot4 username = %v, want StorageBot4", userAccts.Accounts[1].Username)
	}
	if userAccts.Accounts[1].ChannelsAccessible != 0 || userAccts.Accounts[1].ChannelsTotal != 1 {
		t.Fatalf("bot4 channels = %d/%d, want 0/1", userAccts.Accounts[1].ChannelsAccessible, userAccts.Accounts[1].ChannelsTotal)
	}

	// 2) GET /api/admin/accounts reports missing_channels for bot4.
	var adminAccts struct {
		Accounts []adminAccount `json:"accounts"`
	}
	rec = call(handler, "GET", "/api/admin/accounts", "", adminCookie, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &adminAccts); err != nil {
		t.Fatal(err)
	}
	if len(adminAccts.Accounts[0].MissingChannels) != 0 {
		t.Fatalf("bot1 missing_channels = %v, want empty", adminAccts.Accounts[0].MissingChannels)
	}
	if len(adminAccts.Accounts[1].MissingChannels) != 1 || adminAccts.Accounts[1].MissingChannels[0].TelegramID != 555 {
		t.Fatalf("bot4 missing_channels = %+v, want channel 555", adminAccts.Accounts[1].MissingChannels)
	}

	// 3) GET /api/admin/channels reports missing_accounts containing bot4.
	var chResp struct {
		Channels []channel `json:"channels"`
	}
	rec = call(handler, "GET", "/api/admin/channels", "", adminCookie, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &chResp); err != nil {
		t.Fatal(err)
	}
	if len(chResp.Channels) != 1 || chResp.Channels[0].AdminAccounts != 1 || len(chResp.Channels[0].MissingAccounts) != 1 {
		t.Fatalf("channels = %+v", chResp.Channels)
	}
	if chResp.Channels[0].MissingAccounts[0].Username == nil || *chResp.Channels[0].MissingAccounts[0].Username != "StorageBot4" {
		t.Fatalf("missing account = %+v, want StorageBot4", chResp.Channels[0].MissingAccounts[0])
	}

	// 4) Now test syncChannelAccess directly with stubAdminStorage:
	// First check while bot4 is still missing.
	srv := &server{db: database, storage: stub, accounts: accounts.NewStore(database, nil)}
	srv.router = accounts.NewRouter(srv.accounts, nil)
	summary, err := srv.syncChannelAccess(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Checked != 2 || summary.Granted != 1 || summary.Missing != 1 || summary.Errors != 0 {
		t.Fatalf("initial sync summary = %+v, want checked=2 granted=1 missing=1", summary)
	}

	// Grant bot4 admin rights in Telegram, then re-sync!
	stub.setAdmin(tg.AccountID(bot4ID), 555, true)
	summary, err = srv.syncChannelAccess(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Checked != 2 || summary.Granted != 2 || summary.Missing != 0 || summary.Errors != 0 {
		t.Fatalf("after-grant sync summary = %+v, want checked=2 granted=2 missing=0", summary)
	}

	// Verify API now reports 1/1 for both bots and empty missing_accounts.
	rec = call(handler, "GET", "/api/accounts", "", adminCookie, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &userAccts); err != nil {
		t.Fatal(err)
	}
	if userAccts.Accounts[1].ChannelsAccessible != 1 || userAccts.Accounts[1].ChannelsTotal != 1 {
		t.Fatalf("bot4 after sync = %d/%d, want 1/1", userAccts.Accounts[1].ChannelsAccessible, userAccts.Accounts[1].ChannelsTotal)
	}

	// Revoke bot1 in Telegram, re-sync, verify it becomes missing.
	stub.setAdmin(tg.AccountID(bot1ID), 555, false)
	summary, err = srv.syncChannelAccess(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Checked != 2 || summary.Granted != 1 || summary.Missing != 1 {
		t.Fatalf("after-revoke sync summary = %+v, want checked=2 granted=1 missing=1", summary)
	}
	rec = call(handler, "GET", "/api/admin/accounts", "", adminCookie, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &adminAccts); err != nil {
		t.Fatal(err)
	}
	if len(adminAccts.Accounts[0].MissingChannels) != 1 {
		t.Fatalf("bot1 after revoke missing_channels = %+v, want 1", adminAccts.Accounts[0].MissingChannels)
	}

	// Verify POST /api/admin/channels/check endpoint works (with empty body and with {}).
	call(handler, "POST", "/api/admin/channels/check", "", adminCookie, 200)
	call(handler, "POST", "/api/admin/channels/check", `{}`, adminCookie, 200)
}
