package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/recover"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

func TestSetupAndSession(t *testing.T) {
	dbtest.ForEachDialect(t, testSetupAndSession)
}

func testSetupAndSession(t *testing.T, database *db.DB) {
	handler, closeStorage := New(database, &config.Config{
		Crypto:  config.CryptoConfig{KeyFile: filepath.Join(t.TempDir(), "master.key")},
		DataDir: t.TempDir(), Telegram: config.TelegramConfig{Backend: "fake"},
	}, nil)
	defer closeStorage()
	const credentials = `{"username":"owner","password":"long-test-password"}`
	call := func(method, path, body string, csrf bool, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		if csrf {
			request.Header.Set("X-TGD-CSRF", "1")
		}
		if cookie != nil {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, response.Code, want, response.Body)
		}
		return response
	}
	call("GET", "/api/auth/me", "", false, nil, 401)
	call("POST", "/api/setup/admin", credentials, false, nil, 403)
	session := call("POST", "/api/setup/admin", credentials, true, nil, 201).Result().Cookies()[0]
	if !session.HttpOnly || session.SameSite != http.SameSiteLaxMode {
		t.Fatalf("incorrect session cookie attributes")
	}
	call("POST", "/api/setup/admin", credentials, true, nil, 409)
	call("GET", "/api/auth/me", "", false, session, 200)
	folder := call("POST", "/api/nodes", `{"parent_id":"0","name":"Movies"}`, true, session, 201)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(folder.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("missing folder ID: %s", folder.Body)
	}
	call("POST", "/api/nodes", `{"parent_id":"0","name":"Movies"}`, true, session, 409)
	call("POST", "/api/nodes", `{"parent_id":"0","name":"Movies","exist_ok":true}`, true, session, 200)
	call("GET", "/api/nodes/"+created.ID, "", false, session, 200)
	list := call("GET", "/api/nodes/0/children", "", false, session, 200)
	if !strings.Contains(list.Body.String(), `"total":1`) {
		t.Fatalf("folder missing from root listing: %s", list.Body)
	}
	call("GET", "/api/admin/users", "", false, session, 200)
	call("GET", "/api/admin/jobs?limit=2", "", false, session, 200)
	call("PATCH", "/api/admin/users/1", `{"disabled":true}`, true, session, 409)
	friend := call("POST", "/api/admin/users", `{"username":"friend","password":"another-long-password","role":"user","quota_bytes":0}`, true, session, 201)
	var account struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(friend.Body.Bytes(), &account); err != nil || account.ID == "" {
		t.Fatalf("missing user ID: %s", friend.Body)
	}
	friendSession := call("POST", "/api/auth/login", `{"username":"friend","password":"another-long-password"}`, true, nil, 200).Result().Cookies()[0]
	call("GET", "/api/admin/users", "", false, friendSession, 403)
	call("GET", "/api/nodes/"+created.ID, "", false, friendSession, 404)
	call("POST", "/api/nodes", `{"parent_id":"`+created.ID+`","name":"Private"}`, true, friendSession, 404)
	call("PATCH", "/api/admin/users/"+account.ID, `{"disabled":true,"quota_bytes":null}`, true, session, 200)
	call("GET", "/api/auth/me", "", false, friendSession, 401)
	invitation := call("POST", "/api/admin/invites", `{"role":"user","expires_in_hours":4}`, true, session, 201)
	var issued invite
	if err := json.Unmarshal(invitation.Body.Bytes(), &issued); err != nil || issued.URL == "" {
		t.Fatalf("invalid invitation: %s", invitation.Body)
	}
	invitePath := "/api/invites/" + strings.TrimPrefix(issued.URL, "/invite/")
	call("GET", invitePath, "", false, nil, 200)
	call("POST", invitePath+"/accept", `{"username":"invitee","password":"another-long-password"}`, true, nil, 201)
	call("POST", invitePath+"/accept", `{"username":"second","password":"another-long-password"}`, true, nil, 404)
	call("POST", "/api/auth/logout", "", true, session, 204)
	call("GET", "/api/auth/me", "", false, session, 401)
	call("POST", "/api/auth/login", credentials, true, nil, 200)
}

func TestEncryptedUploadResumeAndRange(t *testing.T) {
	dbtest.ForEachDialect(t, testEncryptedUploadResumeAndRange)
}

func testEncryptedUploadResumeAndRange(t *testing.T, database *db.DB) {
	dir := t.TempDir()
	cfg := &config.Config{
		Crypto:  config.CryptoConfig{KeyFile: filepath.Join(dir, "master.key")},
		DataDir: dir, Telegram: config.TelegramConfig{Backend: "fake"},
	}
	if runtime.GOOS == "linux" {
		cfg.DownloadCache.MaxBytes = 8 << 20
	}
	handler, closeStorage := New(database, cfg, nil)
	defer func() { _ = closeStorage() }()
	var session *http.Cookie
	call := func(method, path string, data []byte, length int64, rangeHeader string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		if length > 0 {
			req.ContentLength = length
		}
		req.Header.Set("X-TGD-CSRF", "1")
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		if session != nil {
			req.AddCookie(session)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, out.Code, want, out.Body)
		}
		return out
	}
	session = call("POST", "/api/setup/admin", []byte(`{"username":"owner","password":"long-test-password"}`), 0, "", 201).Result().Cookies()[0]
	call("POST", "/api/setup/encryption", []byte(`{"passphrase":"a-test-vault-passphrase"}`), 0, "", 200)
	call("POST", "/api/admin/accounts", []byte(`{"kind":"bot","token":"offline-test-token","label":"Dev"}`), 0, "", 201)
	call("POST", "/api/admin/channels", []byte(`{"owner_user_id":"1","telegram_id":100}`), 0, "", 201)
	vaultDeadline := time.Now().Add(8 * time.Second)
	for {
		var published bool
		if err := database.QueryRowContext(t.Context(), "SELECT is_vault_published FROM channels WHERE telegram_id=100").Scan(&published); err != nil {
			t.Fatal(err)
		}
		if published {
			break
		}
		if time.Now().After(vaultDeadline) {
			t.Fatal("vault was not published before upload")
		}
		time.Sleep(50 * time.Millisecond)
	}
	folderResponse := call("POST", "/api/nodes", []byte(`{"parent_id":"0","name":"Original"}`), 0, "", 201)
	var folder node
	if err := json.Unmarshal(folderResponse.Body.Bytes(), &folder); err != nil || folder.ID == "" {
		t.Fatalf("invalid folder: %s", folderResponse.Body)
	}
	plain := make([]byte, 4*contenthash.SegmentSize+67)
	for i := range plain {
		plain[i] = byte(i % 251)
	}
	body := fmt.Appendf(nil, `{"parent_id":"%s","name":"data.bin","size":%d,"mtime":1764670000}`, folder.ID, len(plain))
	created := call("POST", "/api/uploads", body, 0, "", 201)
	var upload struct {
		ID        string `json:"upload_id"`
		ChunkSize int    `json:"chunk_size"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &upload); err != nil || upload.ID == "" {
		t.Fatalf("missing upload ID: %s", created.Body)
	}
	base := "/api/uploads/" + upload.ID
	part := base + "/parts/1?offset="
	if upload.ChunkSize != 2*contenthash.SegmentSize {
		t.Fatalf("incorrect encrypted chunk size: %d", upload.ChunkSize)
	}
	boundary := upload.ChunkSize
	call("PUT", part+"0", plain[:boundary], 0, "", 200)
	uploadID, _ := strconv.ParseInt(upload.ID, 10, 64)
	// Model a pre-migration upload with only a piece prefix and digests.
	if _, err := database.ExecContext(t.Context(), database.Rebind(`UPDATE upload_parts
		SET chunk_confirmed=0, chunk_tail=NULL WHERE upload_id=?`), uploadID); err != nil {
		t.Fatal(err)
	}
	legacyOffset := contenthash.SegmentSize
	call("PUT", part+strconv.Itoa(legacyOffset), plain[legacyOffset:boundary], 0, "", 200)
	var tail []byte
	if err := database.QueryRowContext(t.Context(), database.Rebind(`SELECT chunk_tail FROM upload_parts
		WHERE upload_id=?`), uploadID).Scan(&tail); err != nil {
		t.Fatal(err)
	}
	if len(tail) == 0 || len(tail) >= tg.PieceSize {
		t.Fatalf("expected a sub-piece ciphertext suffix, got %d bytes", len(tail))
	}
	call("PUT", part+strconv.Itoa(boundary), plain[boundary:boundary+contenthash.SegmentSize], int64(boundary), "", 400)
	if err := closeStorage(); err != nil {
		t.Fatal(err)
	}
	handler, closeStorage = New(database, cfg, nil)
	status := call("GET", base, nil, 0, "", 200)
	var progress struct {
		Parts []struct {
			Confirmed int `json:"confirmed"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &progress); err != nil || len(progress.Parts) != 1 ||
		progress.Parts[0].Confirmed != boundary {
		t.Fatalf("incorrect resumed offset: %s", status.Body)
	}
	changed := bytes.Clone(plain[boundary : 2*boundary])
	changed[0] ^= 1
	call("PUT", part+strconv.Itoa(boundary), changed, 0, "", 409)
	call("PUT", part+strconv.Itoa(boundary), plain[boundary:2*boundary], 0, "", 200)
	offset := 2 * boundary
	// Simulate a crash after the durable send intent but before Telegram
	// received the document. A complete scan must permit the same send.
	if _, err := database.ExecContext(t.Context(), database.Rebind("UPDATE upload_parts SET sending=TRUE, send_floor=0 WHERE upload_id=?"), uploadID); err != nil {
		t.Fatal(err)
	}
	finished := call("PUT", part+strconv.Itoa(offset), plain[offset:], 0, "", 200)
	var result struct {
		Node struct {
			ID string `json:"id"`
		} `json:"node"`
	}
	if err := json.Unmarshal(finished.Body.Bytes(), &result); err != nil || result.Node.ID == "" {
		t.Fatalf("upload did not create a file: %s", finished.Body)
	}
	start, end := offset-37, offset+67
	content := call("GET", "/api/nodes/"+result.Node.ID+"/content", nil, 0, fmt.Sprintf("bytes=%d-%d", start, end-1), 206)
	if !bytes.Equal(content.Body.Bytes(), plain[start:end]) {
		t.Fatalf("range returned %d incorrect bytes", content.Body.Len())
	}
	if runtime.GOOS == "linux" {
		// This plaintext block straddles two aligned stored windows.
		cross := offset - tgcrypto.BlockSize
		path := "/api/nodes/" + result.Node.ID + "/content"
		rangeHeader := fmt.Sprintf("bytes=%d-%d", cross, cross+1)
		content := call("GET", path, nil, 0, rangeHeader, 206)
		if !bytes.Equal(content.Body.Bytes(), plain[cross:cross+2]) {
			t.Fatal("incorrect range across a stored window boundary")
		}
		cacheDir := filepath.Join(dir, "download-cache")
		entries, err := filepath.Glob(filepath.Join(cacheDir, "*.chunk"))
		if err != nil || len(entries) != 2 {
			t.Fatalf("encrypted range should cache two stored windows, got %v (%v)", entries, err)
		}
		var ref tg.MessageRef
		if err := database.QueryRowContext(t.Context(), database.Rebind(`SELECT c.telegram_id, p.message_id
			FROM file_parts p JOIN channels c ON c.id = p.channel_id WHERE p.node_id = ?`), result.Node.ID).
			Scan(&ref.Channel, &ref.MessageID); err != nil {
			t.Fatal(err)
		}
		backing := fake.New(fake.Options{Dir: filepath.Join(dir, "telegram-fake")})
		for i := offset/tg.MaxReadLimit - 1; i <= offset/tg.MaxReadLimit; i++ {
			raw, err := backing.ReadRange(t.Context(), 1, ref, int64(i)*tg.MaxReadLimit, tg.MaxReadLimit)
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, entry := range entries {
				data, err := os.ReadFile(entry)
				if err != nil {
					t.Fatal(err)
				}
				found = found || (len(data) == len(raw)+32 && bytes.Equal(data[:len(raw)], raw))
			}
			if !found {
				t.Fatalf("stored window %d is missing from the disk cache", i)
			}
		}
		docs, err := filepath.Glob(filepath.Join(dir, "telegram-fake", "docs", "*"))
		if err != nil || len(docs) != 1 {
			t.Fatalf("expected one fake document, got %v (%v)", docs, err)
		}
		if err := closeStorage(); err != nil {
			t.Fatal(err)
		}
		handler, closeStorage = New(database, cfg, nil)
		// Make the upstream document unavailable without changing the node or its access.
		offline := filepath.Join(dir, "offline-document")
		if err := os.Rename(docs[0], offline); err != nil {
			t.Fatal(err)
		}
		content = call("GET", path, nil, 0, rangeHeader, 206)
		if err := os.Rename(offline, docs[0]); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(content.Body.Bytes(), plain[cross:cross+2]) {
			t.Fatal("restarted server did not serve the range from cached ciphertext")
		}
	}
	call("PATCH", "/api/nodes/"+folder.ID, []byte(`{"name":"Renamed"}`), 0, "", 200)
	call("PATCH", "/api/admin/settings", []byte(`{"values":{"dedup-min-bytes":0,"caption-mode":"encrypted"}}`), 0, "", 200)
	hasher := contenthash.New()
	_, _ = hasher.Write(plain)
	digests := make([]string, 0, 3)
	for _, digest := range hasher.Segments() {
		digests = append(digests, contenthash.Hex(digest))
	}
	proof, _ := json.Marshal(map[string]any{"parent_id": "0", "name": "duplicate.bin", "size": len(plain),
		"mtime": 1764670000, "segment_hashes": digests})
	duplicate := call("POST", "/api/uploads", proof, 0, "", 200)
	if !strings.Contains(duplicate.Body.String(), `"deduplicated":true`) {
		t.Fatalf("expected a Telegram-side copy: %s", duplicate.Body)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		var published, captionsReady bool
		if err := database.QueryRowContext(t.Context(), `SELECT is_vault_published, NOT EXISTS (
			SELECT 1 FROM file_parts p JOIN nodes n ON n.id=p.node_id WHERE p.caption_rev_applied<n.caption_rev
		) FROM channels WHERE telegram_id = 100`).Scan(&published, &captionsReady); err != nil {
			t.Fatal(err)
		}
		if published && captionsReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("vault or captions did not synchronize")
		}
		time.Sleep(50 * time.Millisecond)
	}
	telegramDetails := call("GET", "/api/nodes/"+result.Node.ID+"/telegram", nil, 0, "", 200)
	var telegramInfo struct {
		Parts []telegramPart `json:"parts"`
	}
	if err := json.Unmarshal(telegramDetails.Body.Bytes(), &telegramInfo); err != nil || len(telegramInfo.Parts) != 1 {
		t.Fatalf("invalid Telegram details: %s", telegramDetails.Body)
	}
	key, err := loadKey(cfg.Crypto.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := caption.Parse(telegramInfo.Parts[0].Caption, &key)
	if err != nil || meta.Path != "/Renamed/data.bin" {
		t.Fatalf("caption did not follow folder rename: %+v, %v", meta, err)
	}
	if err := closeStorage(); err != nil {
		t.Fatal(err)
	}
	recoveredDB, err := db.Open(t.Context(), "sqlite", filepath.Join(t.TempDir(), "recovered.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveredDB.Close()
	var recoveredKey tgcrypto.MasterKey
	report, err := recover.Run(t.Context(), recoveredDB, fake.New(fake.Options{Dir: filepath.Join(dir, "telegram-fake")}), 1,
		recover.Options{Channels: []int64{100}, Passphrase: "a-test-vault-passphrase",
			SaveKey: func(key tgcrypto.MasterKey) error { recoveredKey = key; return nil }})
	if err != nil || report.Files != 2 || report.Skipped != 0 || recoveredKey == (tgcrypto.MasterKey{}) {
		t.Fatalf("recovery failed: %+v %v", report, err)
	}
	var count int
	if err := recoveredDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes n
		JOIN users u ON n.user_id=u.id WHERE u.username='owner' AND u.disabled_at IS NOT NULL AND n.encrypted = TRUE`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("recovered %d encrypted files for disabled owner: %v", count, err)
	}

	handler, closeStorage = New(database, cfg, nil)
	ids := fmt.Appendf(nil, `{"ids":[%q]}`, folder.ID)
	call("POST", "/api/nodes/trash", ids, 0, "", 204)
	call("GET", "/api/nodes/"+result.Node.ID+"/content", nil, 0, "", 404)
	call("POST", "/api/trash/restore", ids, 0, "", 200)
	call("GET", "/api/nodes/"+result.Node.ID+"/content", nil, 0, "bytes=2-9", 206)
	call("POST", "/api/nodes/trash", ids, 0, "", 204)
	call("POST", "/api/trash/delete", ids, 0, "", 204)
	deadline = time.Now().Add(8 * time.Second)
	for {
		var remains bool
		if err := database.QueryRowContext(t.Context(), database.Rebind("SELECT EXISTS (SELECT 1 FROM nodes WHERE uid = ?)"), meta.ID).Scan(&remains); err != nil {
			t.Fatal(err)
		}
		if !remains {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("purge did not delete the trashed document")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := closeStorage(); err != nil {
		t.Fatal(err)
	}
	tgStore := fake.New(fake.Options{Dir: filepath.Join(dir, "telegram-fake")})
	messages, err := tgStore.GetMessages(t.Context(), 1, 100, []int{telegramInfo.Parts[0].Message})
	if err != nil || len(messages) != 0 {
		t.Fatalf("purge left source message accessible: %d messages, %v", len(messages), err)
	}

}
