package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestEditContent(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				cfg := &config.Config{Crypto: config.CryptoConfig{RequireUnlock: encrypted}}
				h, c := phase1API(t, database, cfg)
				setup := `{"passphrase":null}`
				if encrypted {
					setup = `{"passphrase":"a-test-vault-passphrase"}`
				}
				phase1Request(t, h, c, "POST", "/api/setup/encryption", setup, 200, "")
				phase1Request(t, h, c, "POST", "/api/admin/accounts", `{"kind":"bot","token":"offline-test-token","label":"Dev"}`, 201, "")
				phase1Request(t, h, c, "POST", "/api/admin/channels", `{"owner_user_id":"1","telegram_id":100}`, 201, "")
				if encrypted {
					waitForVaultRotationTest(t, database, "publish vault", "SELECT is_vault_published FROM channels WHERE telegram_id=100")
				}
				path := uploadPreviewFile(t, database, h, c, "notes.md", "text/markdown", []byte("original"))
				if encrypted {
					locked, closeAPI := New(database, cfg, nil)
					phase1Request(t, locked, c, "PUT", path, "", 423, "key_locked")
					phase1Request(t, locked, c, "PUT", path, "locked", 423, "key_locked")
					_ = closeAPI()
				}
				modified := time.Unix(1764670000, 0).UTC()
				for _, body := range []string{"# edited\n", "", strings.Repeat("x", 2<<20)} {
					r := httptest.NewRequest("PUT", path, strings.NewReader(body))
					r.AddCookie(c)
					r.Header.Set("X-TGD-CSRF", "1")
					r.Header.Set("X-TGD-Expected-Modified", modified.Format(time.RFC3339Nano))
					out := s3Expect(t, h, r, 200)
					var n node
					if err := json.Unmarshal(out.Body.Bytes(), &n); err != nil {
						t.Fatal(err)
					}
					parts := 1
					if body == "" {
						parts = 0
					}
					if n.ID == "" || n.Name != "notes.md" || n.MIME != "text/markdown" ||
						n.Size != int64(len(body)) || n.Encrypted != encrypted || n.Hash == nil ||
						n.PartCount != parts || n.Status == "" || !n.Modified.After(modified) {
						t.Fatalf("invalid replacement: %+v", n)
					}
					phase1Request(t, h, c, "GET", path, "", 404, "")
					path = "/api/nodes/" + n.ID + "/content"
					modified = n.Modified
					if got := phase1Request(t, h, c, "GET", path, "", 200, "").Body.String(); got != body {
						t.Fatalf("read back %d bytes, want %d", len(got), len(body))
					}
				}
				waitForVaultRotationTest(t, database, "purge old nodes", "SELECT COUNT(*) = 1 FROM nodes WHERE name = 'notes.md'")
			})
		})
	}
}

func TestEditContentFailures(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := previewAPI(t, database)
		path := uploadPreviewFile(t, database, h, c, "notes.md", "", []byte("original"))
		for _, id := range []string{"-1", "0", "bad"} {
			phase1Request(t, h, c, "PUT", "/api/nodes/"+id+"/content", "", 400, "invalid_id")
		}
		phase1Request(t, h, nil, "PUT", path, "", 401, "unauthenticated")
		phase1Request(t, h, signIn(t, h, "other", "user"), "PUT", path, "", 404, "not_found")
		phase1Request(t, h, c, "PUT", "/api/nodes/99999/content", "", 404, "not_found")
		dir := storageNode(t, database, 1, nil, "folder", "dir", "", 0, false, time.Now().UTC())
		phase1Request(t, h, c, "PUT", fmt.Sprintf("/api/nodes/%d/content", dir), "", 400, "invalid_request")
		phase1Request(t, h, c, "PUT", path, strings.Repeat("a", (2<<20)+1), 413, "payload_too_large")
		for _, tc := range []struct {
			header string
			status int
			code   string
		}{{"bad", 400, "invalid_request"}, {"", 400, "invalid_request"}, {"2020-01-01T00:00:00Z", 409, "edit_conflict"}, {"no csrf", 403, "csrf"}} {
			r := httptest.NewRequest("PUT", path, nil)
			r.AddCookie(c)
			if tc.header != "no csrf" {
				r.Header.Set("X-TGD-CSRF", "1")
				r.Header.Set("X-TGD-Expected-Modified", tc.header)
			}
			out := s3Expect(t, h, r, tc.status)
			if !strings.Contains(out.Body.String(), `"code":"`+tc.code+`"`) {
				t.Fatal(out.Body)
			}
		}
		// Duplicate X-TGD-Expected-Modified headers are rejected.
		dupReq := httptest.NewRequest("PUT", path, strings.NewReader("dup"))
		dupReq.AddCookie(c)
		dupReq.Header.Set("X-TGD-CSRF", "1")
		dupReq.Header.Add("X-TGD-Expected-Modified", "2026-01-01T00:00:00Z")
		dupReq.Header.Add("X-TGD-Expected-Modified", "2026-01-01T00:00:00Z")
		if out := s3Expect(t, h, dupReq, 400); !strings.Contains(out.Body.String(), `"code":"invalid_request"`) {
			t.Fatal(out.Body)
		}
		// Matching timestamp with non-UTC offset succeeds.
		var cur node
		storageGet(t, h, c, strings.TrimSuffix(path, "/content"), &cur)
		tzReq := httptest.NewRequest("PUT", path, strings.NewReader("original"))
		tzReq.AddCookie(c)
		tzReq.Header.Set("X-TGD-CSRF", "1")
		tzReq.Header.Set("X-TGD-Expected-Modified", cur.Modified.In(time.FixedZone("TRT", 3*3600)).Format(time.RFC3339Nano))
		var tzSaved node
		if err := json.NewDecoder(s3Expect(t, h, tzReq, 200).Body).Decode(&tzSaved); err != nil {
			t.Fatal(err)
		}
		path = "/api/nodes/" + tzSaved.ID + "/content"
		phase1SQL(t, database, "UPDATE users SET quota_bytes=8 WHERE id=1")
		phase1Request(t, h, c, "PUT", path, "too much", 413, "quota_exceeded")
		if got := phase1Request(t, h, c, "GET", path, "", 200, "").Body.String(); got != "original" {
			t.Fatal(got)
		}
		phase1SQL(t, database, "UPDATE nodes SET trashed_at=? WHERE name='notes.md'", time.Now().UTC())
		phase1Request(t, h, c, "PUT", path, "", 404, "not_found")
	})
}
