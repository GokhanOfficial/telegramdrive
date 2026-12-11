package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/pressly/goose/v3"
)

func isolationJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAccountOwnershipMigration(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		dialect, dir := goose.DialectSQLite3, "sqlite"
		if d.Dialect == db.Postgres {
			dialect, dir = goose.DialectPostgres, "postgres"
		}
		migrations, err := goose.NewProvider(dialect, d.DB, os.DirFS("../db/migrations/"+dir))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := migrations.DownTo(t.Context(), 23); err != nil {
			t.Fatal(err)
		}
		phase1SQL(t, d, `INSERT INTO users (username,password_hash,role,created_at,disabled_at) VALUES
			('friend','unused','user',CURRENT_TIMESTAMP,NULL),
			('disabled','unused','admin',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
			('owner','unused','admin',CURRENT_TIMESTAMP,NULL),
			('second-admin','unused','admin',CURRENT_TIMESTAMP,NULL)`)
		phase1SQL(t, d, "INSERT INTO accounts (kind,created_at) VALUES ('bot',CURRENT_TIMESTAMP)")
		phase1SQL(t, d, `INSERT INTO channels (telegram_id,owner_user_id,created_at)
			SELECT 111,id,CURRENT_TIMESTAMP FROM users WHERE username='owner'
			UNION ALL SELECT 222,id,CURRENT_TIMESTAMP FROM users WHERE username='friend'`)
		phase1SQL(t, d, `INSERT INTO account_channels (account_id,channel_id,is_admin)
			SELECT a.id,c.id,TRUE FROM accounts a CROSS JOIN channels c`)
		if _, err := migrations.UpTo(t.Context(), 24); err != nil {
			t.Fatal(err)
		}
		var owner string
		if err := d.QueryRowContext(t.Context(), `SELECT u.username FROM accounts a
			JOIN users u ON u.id = a.owner_user_id`).Scan(&owner); err != nil || owner != "owner" {
			t.Fatalf("migrated owner = %q, err = %v", owner, err)
		}
		var grantCount int
		if err := d.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM account_channels`).Scan(&grantCount); err != nil || grantCount != 2 {
			t.Fatalf("migration should preserve legacy account_channels rows without destructive delete; got count=%d, err=%v", grantCount, err)
		}
		var ownedTelegramID int64
		if err := d.QueryRowContext(t.Context(), `SELECT SUM(c.telegram_id) FROM account_channels ac
			JOIN accounts a ON a.id = ac.account_id
			JOIN channels c ON c.id = ac.channel_id AND c.owner_user_id = a.owner_user_id`).Scan(&ownedTelegramID); err != nil || ownedTelegramID != 111 {
			t.Fatalf("owner-matched channel grants = %d, err = %v", ownedTelegramID, err)
		}
		if _, err := d.ExecContext(t.Context(), "DELETE FROM users WHERE username = 'owner'"); err == nil {
			t.Fatal("account owner was deleted despite the foreign key")
		}

		if _, err := migrations.DownTo(t.Context(), 23); err != nil {
			t.Fatal(err)
		}
		phase1SQL(t, d, "UPDATE users SET disabled_at=CURRENT_TIMESTAMP WHERE role='admin'")
		if _, err := migrations.UpTo(t.Context(), 24); err != nil {
			t.Fatal(err)
		}
		if err := d.QueryRowContext(t.Context(), `SELECT u.username FROM accounts a
			JOIN users u ON u.id = a.owner_user_id`).Scan(&owner); err != nil || owner != "friend" {
			t.Fatalf("fallback migrated owner = %q, err = %v", owner, err)
		}
	})
}

func TestSelfServiceStorageIsolation(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		handler, admin := phase1API(t, d, &config.Config{})
		call := func(cookie *http.Cookie, method, path, body string, status int, code string) []byte {
			t.Helper()
			return phase1Request(t, handler, cookie, method, path, body, status, code).Body.Bytes()
		}
		type idResponse struct{ ID string }
		friendID := isolationJSON[idResponse](t, call(admin, "POST", "/api/admin/users",
			`{"username":"friend","password":"another-long-password","role":"user"}`, 201, "")).ID
		friend := phase1Request(t, handler, nil, "POST", "/api/auth/login",
			`{"username":"friend","password":"another-long-password"}`, 200, "").Result().Cookies()[0]
		call(admin, "POST", "/api/setup/encryption", `{"passphrase":null}`, 200, "")
		adminBot := isolationJSON[idResponse](t, call(admin, "POST", "/api/admin/accounts",
			`{"kind":"bot","token":"offline-owner-bot"}`, 201, "")).ID
		adminChannel := isolationJSON[idResponse](t, call(admin, "POST", "/api/admin/channels",
			`{"owner_user_id":"1","telegram_id":111}`, 201, "")).ID
		checkReadiness := func(ready bool, accounts, channels int) {
			t.Helper()
			body := call(friend, "GET", "/api/auth/me", "", 200, "")
			got := isolationJSON[struct {
				Ready    *bool `json:"storage_ready"`
				Accounts int   `json:"own_accounts_count"`
				Channels int   `json:"own_channels_count"`
			}](t, body)
			if got.Ready == nil || *got.Ready != ready || got.Accounts != accounts || got.Channels != channels {
				t.Fatalf("unexpected storage readiness: %s", body)
			}
		}
		checkReadiness(false, 0, 0)
		const upload = `{"parent_id":"0","name":"inside.txt","size":5}`
		call(friend, "POST", "/api/uploads", upload, 409, "storage_required")
		for _, path := range []string{"/api/accounts", "/api/me/accounts", "/api/me/channels"} {
			body := call(friend, "GET", path, "", 200, "")
			if !bytes.Contains(body, []byte(`":[]`)) {
				t.Fatalf("foreign storage visible at %s: %s", path, body)
			}
		}
		call(friend, "POST", "/api/me/accounts", `{"kind":"bot","token":"offline-owner-bot"}`, 409, "account_exists")
		call(friend, "POST", "/api/me/channels", `{"telegram_id":222}`, 400, "account_required")
		call(friend, "PATCH", "/api/me/accounts/"+adminBot, `{"label":"changed"}`, 404, "not_found")
		call(friend, "DELETE", "/api/me/accounts/"+adminBot, "", 404, "not_found")
		call(friend, "PATCH", "/api/me/channels/"+adminChannel, `{"active":false}`, 404, "not_found")
		call(friend, "DELETE", "/api/me/channels/"+adminChannel, "", 404, "not_found")
		call(friend, "POST", "/api/me/channels/check", fmt.Sprintf(`{"account_id":%q}`, adminBot), 404, "not_found")
		call(friend, "POST", "/api/me/channels/check", fmt.Sprintf(`{"channel_id":%q}`, adminChannel), 404, "not_found")

		bot := isolationJSON[idResponse](t, call(friend, "POST", "/api/me/accounts",
			`{"kind":"bot","token":"offline-friend-bot","owner_user_id":"1"}`, 201, "")).ID
		checkReadiness(false, 1, 0)
		call(friend, "POST", "/api/me/channels", `{"telegram_id":111}`, 409, "channel_exists")
		call(admin, "DELETE", "/api/admin/users/"+friendID, "", 409, "user_in_use")
		ch := isolationJSON[channel](t, call(friend, "POST", "/api/me/channels",
			`{"owner_user_id":"1","telegram_id":222}`, 201, ""))
		if ch.Owner.ID != friendID || ch.AdminAccounts != 1 || len(ch.MissingAccounts) != 0 {
			t.Fatalf("unexpected channel ownership or access: %+v", ch)
		}
		checkReadiness(true, 1, 1)
		call(friend, "POST", "/api/me/channels/check", fmt.Sprintf(`{"account_id":%q,"channel_id":%q}`, bot, ch.ID), 200, "")
		call(friend, "PATCH", "/api/me/channels/"+ch.ID, `{"active":false}`, 200, "")
		checkReadiness(false, 1, 0)
		call(friend, "PATCH", "/api/me/channels/"+ch.ID, `{"active":true}`, 200, "")
		// A stale cross-owner grant must not become an upload writer or read fallback.
		phase1SQL(t, d, `INSERT INTO account_channels (account_id,channel_id,access_hash,is_admin)
			SELECT a.id,c.id,0,TRUE FROM accounts a CROSS JOIN channels c WHERE a.owner_user_id=1 AND c.telegram_id=222`)
		call(friend, "PATCH", "/api/me/accounts/"+bot, `{"enabled":false}`, 200, "")
		checkReadiness(false, 0, 1)
		call(friend, "POST", "/api/uploads", upload, 409, "storage_required")
		call(friend, "PATCH", "/api/me/accounts/"+bot, `{"enabled":true}`, 200, "")
		created := isolationJSON[struct {
			ID string `json:"upload_id"`
		}](t, call(friend, "POST", "/api/uploads", upload, 201, ""))
		completed := isolationJSON[struct{ Node idResponse }](t, call(friend, "PUT",
			"/api/uploads/"+created.ID+"/parts/1?offset=0", "hello", 200, ""))
		var usedBot, usedChannel string
		if err := d.QueryRowContext(t.Context(), d.Rebind(`SELECT account_id,channel_id FROM upload_parts WHERE upload_id=?`),
			created.ID).Scan(&usedBot, &usedChannel); err != nil || usedBot != bot || usedChannel != ch.ID {
			t.Fatalf("upload assignment = (%s, %s), err = %v", usedBot, usedChannel, err)
		}
		call(friend, "DELETE", "/api/me/accounts/"+bot, "", 409, "account_in_use")
		content := "/api/nodes/" + completed.Node.ID + "/content"
		call(admin, "GET", content, "", 404, "not_found")
		if data := call(friend, "GET", content, "", 200, ""); string(data) != "hello" {
			t.Fatalf("downloaded %q", data)
		}
		ids := fmt.Sprintf(`{"ids":[%q]}`, completed.Node.ID)
		call(friend, "POST", "/api/nodes/trash", ids, 204, "")
		call(friend, "POST", "/api/trash/delete", ids, 204, "")
	})
}

func TestLegacyUploadAssignmentIsReplaced(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		s, _ := correctnessServer(t, d)
		ctx := t.Context()
		now := time.Now().UTC()
		phase1SQL(t, d, "INSERT INTO users (username,password_hash,created_at) VALUES ('friend','unused',?)", now)
		phase1SQL(t, d, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',2,?)", now)
		phase1SQL(t, d, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (2,1,TRUE)")
		u := correctnessUpload(t, s, "resume.bin", contenthash.SegmentSize+1)
		phase1SQL(t, d, `UPDATE upload_parts SET account_id=2, channel_id=1,
			pieces_confirmed=? WHERE upload_id=?`, contenthash.SegmentSize/tg.PieceSize, u.ID)
		p := correctnessPart(t, s, u)
		oldFileID := p.FileID
		if err := s.storeChunk(ctx, u, &p, 1, "owner", contenthash.SegmentSize, u.Size,
			strings.NewReader("x"), func() {}); !errors.Is(err, errUploadRestart) {
			t.Fatalf("resume on foreign assignment: got %v, want restart at offset zero", err)
		}
		p = correctnessPart(t, s, u)
		if p.Account == nil || *p.Account != 1 || p.FileID == oldFileID || p.confirmed(u) != 0 {
			t.Fatalf("unsafe replacement: account=%v file=%d confirmed=%d", p.Account, p.FileID, p.confirmed(u))
		}
	})
}

func TestForeignGrantsCannotReadOrCopy(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		s, _ := correctnessServer(t, d)
		ctx := t.Context()
		now := time.Now().UTC()
		phase1SQL(t, d, "UPDATE accounts SET enabled = FALSE")
		phase1SQL(t, d, "INSERT INTO users (username,password_hash,created_at) VALUES ('friend','unused',?)", now)
		phase1SQL(t, d, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',2,?)", now)
		phase1SQL(t, d, "INSERT INTO channels (telegram_id,owner_user_id,created_at) VALUES (200,2,?)", now)
		phase1SQL(t, d, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (2,1,TRUE), (2,2,TRUE)")
		phase1SQL(t, d, `INSERT INTO nodes (uid,user_id,name,kind,size,content_hash,created_at,modified_at)
			VALUES ('11111111111111111111111111111111',1,'private','file',1,'test-hash',?,?)`, now, now)
		phase1SQL(t, d, `INSERT INTO file_parts (node_id,part_no,channel_id,message_id,plain_offset,plain_size,stored_size,part_hash)
			VALUES (1,1,1,1,0,1,1,'test-part-hash')`)
		if readers, err := s.channelReaders(ctx, 1, new(int64(2))); err != nil || len(readers) != 0 {
			t.Errorf("foreign reader selected: %v, err=%v", readers, err)
		}
		if err := d.InTx(ctx, func(tx *sql.Tx) error {
			sources, err := s.dedupSources(ctx, tx, upload{Owner: 2, Size: 1}, "test-hash")
			if err != nil || len(sources) != 0 {
				t.Errorf("foreign dedup candidate: %v, err=%v", sources, err)
			}
			routes, err := s.copyRoutes(ctx, tx, 1, 2, 100, 0, nil, false)
			if err != nil || len(routes) != 0 {
				t.Errorf("foreign copy route: %+v, err=%v", routes, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		p := uploadPart{No: 1, Account: new(int64(2)), Channel: new(int64(2))}
		_, _, err := s.selectCopyRoute(ctx, upload{Owner: 2, CopySource: new(int64(1))}, &p)
		if !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, errCopyUnavailable) {
			t.Fatalf("restored foreign copy route: %v", err)
		}
	})
}

func TestAccountAPIOverrides(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		cfg := &config.Config{Telegram: config.TelegramConfig{AppID: 55, AppHash: "offline-default-hash"}}
		handler, admin := phase1API(t, d, cfg)
		call := func(method, path, body string, status int, code string) []byte {
			t.Helper()
			return phase1Request(t, handler, admin, method, path, body, status, code).Body.Bytes()
		}
		const base = "/api/me/accounts"
		for _, invalid := range []string{`"app_id":0`, `"app_hash":""`, `"app_id":2147483648,"app_hash":"test"`, `"app_id":42`, `"app_hash":"test"`, `"app_id":-2,"app_hash":"test"`, `"app_id":42,"app_hash":"   "`} {
			call("POST", base, `{"kind":"bot","token":"offline-api-bot",`+invalid+`}`, 400, "invalid_api_credentials")
		}
		const customHash = "offline-custom-hash"
		body := call("POST", base, `{"kind":"bot","token":"offline-api-bot","app_id":42,"app_hash":" `+customHash+` "}`, 201, "")
		var view struct {
			ID     string `json:"id"`
			Custom bool   `json:"has_custom_api_credentials"`
			AppID  *int   `json:"custom_app_id"`
		}
		if err := json.Unmarshal(body, &view); err != nil || !view.Custom || view.AppID == nil || *view.AppID != 42 ||
			bytes.Contains(body, []byte(customHash)) || bytes.Contains(body, []byte(`"app_hash"`)) {
			t.Fatalf("invalid account override view: %s", body)
		}
		for _, path := range []string{base, "/api/admin/accounts", "/api/accounts"} {
			body := call("GET", path, "", 200, "")
			if !bytes.Contains(body, []byte(`"server_api_configured":true`)) ||
				!bytes.Contains(body, []byte(`"custom_app_id":42`)) || bytes.Contains(body, []byte(customHash)) {
				t.Fatalf("invalid account list at %s: %s", path, body)
			}
		}
		var ciphertext []byte
		if err := d.QueryRowContext(t.Context(), d.Rebind("SELECT session_enc FROM accounts WHERE id=?"), view.ID).Scan(&ciphertext); err != nil {
			t.Fatal(err)
		}
		if len(ciphertext) == 0 || bytes.Contains(ciphertext, []byte(customHash)) {
			t.Fatal("custom credentials were not encrypted")
		}
		store := &credentialStore{db: d, keyFile: cfg.DataDir + "/telegram-sessions.key"}
		id, err := strconv.ParseInt(view.ID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		creds, err := store.read(t.Context(), tg.AccountID(id))
		if err != nil || creds.BotToken != "offline-api-bot" || creds.AppID != 42 || creds.AppHash != customHash {
			t.Fatal("stored API override did not round-trip")
		}
		call("PATCH", base+"/"+view.ID, `{"app_hash":"incomplete"}`, 400, "invalid_api_credentials")
		call("PATCH", base+"/"+view.ID, `{"clear_api_credentials":true,"app_id":0}`, 400, "invalid_api_credentials")
		call("PATCH", base+"/"+view.ID, `{"app_id":43,"app_hash":"offline-new-hash"}`, 200, "")
		if err := store.SaveSession(t.Context(), tg.AccountID(id), []byte("offline-session")); err != nil {
			t.Fatal(err)
		}
		creds, err = store.read(t.Context(), tg.AccountID(id))
		if err != nil || creds.AppID != 43 || creds.AppHash != "offline-new-hash" || !bytes.Equal(creds.Session, []byte("offline-session")) {
			t.Fatal("session refresh did not preserve the override")
		}
		body = call("PATCH", base+"/"+view.ID, `{"clear_api_credentials":true}`, 200, "")
		if !bytes.Contains(body, []byte(`"has_custom_api_credentials":false`)) || strings.Contains(string(body), "custom_app_id") {
			t.Fatalf("override still visible after clearing: %s", body)
		}
	})
}
