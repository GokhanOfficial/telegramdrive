package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/recover"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

func TestVaultRotationRecoversInactiveChannel(t *testing.T) {
	dbtest.ForEachDSN(t, testVaultRotationRecoversInactiveChannel)
}

func testVaultRotationRecoversInactiveChannel(t *testing.T, driver, dsn string) {
	ctx := t.Context()
	source, err := db.Open(ctx, driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master.key")
	handler, closeStorage := New(source, &config.Config{
		Crypto:  config.CryptoConfig{KeyFile: keyFile},
		DataDir: dir, Telegram: config.TelegramConfig{Backend: "fake"},
	}, nil)
	t.Cleanup(func() { _ = closeStorage() })

	var session *http.Cookie
	call := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-TGD-CSRF", "1")
		if session != nil {
			req.AddCookie(session)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, out.Code, status, out.Body)
		}
		return out
	}

	const oldPassphrase = "test-original-passphrase"
	const newPassphrase = "test-rotated-passphrase"
	const telegramID = 100
	const content = "encrypted test payload"
	session = call("POST", "/api/setup/admin", `{"username":"owner","password":"long-test-password"}`, 201).Result().Cookies()[0]
	call("POST", "/api/setup/encryption", fmt.Sprintf(`{"passphrase":%q}`, oldPassphrase), 200)
	call("POST", "/api/admin/accounts", `{"kind":"bot","token":"offline-test-token","label":"Test"}`, 201)
	registered := call("POST", "/api/admin/channels", fmt.Sprintf(`{"owner_user_id":"1","telegram_id":%d}`, telegramID), 201)
	var original channel
	if err := json.Unmarshal(registered.Body.Bytes(), &original); err != nil || original.ID == "" {
		t.Fatalf("decode registered channel: %v: %s", err, registered.Body)
	}
	waitForVaultRotationTest(t, source, "initial vault", `SELECT is_vault_published FROM channels WHERE telegram_id = 100`)
	var vaultID int
	if err := source.QueryRowContext(ctx, "SELECT vault_message_id FROM channels WHERE telegram_id = 100").Scan(&vaultID); err != nil {
		t.Fatal(err)
	}
	key, err := loadKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}

	call("PATCH", "/api/admin/settings", `{"values":{"caption-mode":"encrypted"}}`, 200)
	uploadBody := func(name string) string {
		return fmt.Sprintf(`{"parent_id":"0","name":%q,"size":%d,"mtime":1764670000}`, name, len(content))
	}
	created := call("POST", "/api/uploads", uploadBody("data.bin"), 201)
	var upload struct {
		ID string `json:"upload_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &upload); err != nil || upload.ID == "" {
		t.Fatalf("decode upload: %v: %s", err, created.Body)
	}
	call("PUT", "/api/uploads/"+upload.ID+"/parts/1?offset=0", content, 200)
	var partID int
	if err := source.QueryRowContext(ctx, `SELECT p.message_id FROM file_parts p
		JOIN channels c ON c.id = p.channel_id WHERE c.telegram_id = 100`).Scan(&partID); err != nil {
		t.Fatal(err)
	}
	call("PATCH", "/api/admin/channels/"+original.ID, `{"active":false}`, 200)

	// Give a second inactive channel a usable account but no existing vault.
	if _, err := source.ExecContext(ctx, `INSERT INTO channels (telegram_id, owner_user_id, active, created_at)
		SELECT 101, owner_user_id, FALSE, created_at FROM channels WHERE telegram_id = 100`); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExecContext(ctx, `INSERT INTO account_channels (account_id, channel_id, is_admin)
		SELECT a.id, c.id, TRUE FROM accounts a CROSS JOIN channels c WHERE c.telegram_id = 101`); err != nil {
		t.Fatal(err)
	}

	call("PATCH", "/api/admin/vault", fmt.Sprintf(`{"current_passphrase":%q,"new_passphrase":%q}`, oldPassphrase, newPassphrase), 204)
	waitForVaultRotationTest(t, source, "rotation job", `SELECT state = 'done' FROM jobs
		WHERE kind = 'vault_publish' ORDER BY id DESC LIMIT 1`)

	target := openVaultRecoveryDB(t, source, driver, dsn)
	storage := fake.New(fake.Options{Dir: filepath.Join(dir, "telegram-fake")})
	var recoveredKey tgcrypto.MasterKey
	report, err := recover.Run(ctx, target, storage, 1, recover.Options{
		Channels: []int64{telegramID}, Passphrase: newPassphrase,
		SaveKey: func(key tgcrypto.MasterKey) error { recoveredKey = key; return nil },
	})
	if err != nil || report.Files != 1 || report.Skipped != 0 || recoveredKey != key {
		t.Fatalf("recover inactive channel with rotated passphrase: %+v, %v", report, err)
	}

	var active, published bool
	var updatedID int
	if err := source.QueryRowContext(ctx, `SELECT active, is_vault_published, vault_message_id
		FROM channels WHERE telegram_id = 100`).Scan(&active, &published, &updatedID); err != nil {
		t.Fatal(err)
	}
	if active || !published || updatedID != vaultID || storage.Pinned(telegramID) != vaultID {
		t.Fatalf("rotated channel: active=%t, published=%t, vault=%d, pinned=%d, want inactive with original vault %d",
			active, published, updatedID, storage.Pinned(telegramID), vaultID)
	}
	top, err := tg.ProbeTopMessageID(ctx, storage, 1, tg.Peer{ChannelID: telegramID})
	// Recovery already consumed one message ID for its deleted probe.
	if err != nil || top != partID+1 {
		t.Fatalf("rotated channel high-water mark = %d, want %d: %v", top, partID+1, err)
	}
	top, err = tg.ProbeTopMessageID(ctx, storage, 1, tg.Peer{ChannelID: 101})
	if err != nil || top != 0 {
		t.Fatalf("inactive channel without a vault received a post: top=%d, err=%v", top, err)
	}
	out := call("POST", "/api/uploads", uploadBody("new.bin"), 409)
	if !strings.Contains(out.Body.String(), `"storage_required"`) {
		t.Fatalf("expected inactive channels to remain ineligible for uploads: %s", out.Body)
	}
}

func waitForVaultRotationTest(t *testing.T, database *db.DB, step, query string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var ready bool
		if err := database.QueryRowContext(ctx, query).Scan(&ready); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if ready {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %v", step, ctx.Err())
		case <-ticker.C:
		}
	}
}

func openVaultRecoveryDB(t *testing.T, source *db.DB, driver, dsn string) *db.DB {
	t.Helper()
	if driver == "sqlite" {
		dsn = filepath.Join(t.TempDir(), "recovered.db")
	} else {
		var schema string
		if err := source.QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&schema); err != nil {
			t.Fatal(err)
		}
		schema += "_recovery"
		identifier := pgx.Identifier{schema}.Sanitize()
		if _, err := source.ExecContext(t.Context(), "CREATE SCHEMA "+identifier); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := source.ExecContext(context.Background(), "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
				t.Errorf("drop recovery schema: %v", err)
			}
		})
		if strings.Contains(dsn, "://") {
			u, err := url.Parse(dsn)
			if err != nil {
				t.Fatal("parse PostgreSQL test DSN")
			}
			query := u.Query()
			query.Set("search_path", schema)
			u.RawQuery = query.Encode()
			dsn = u.String()
		} else {
			dsn += " search_path=" + schema
		}
	}
	target, err := db.Open(t.Context(), driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	return target
}
