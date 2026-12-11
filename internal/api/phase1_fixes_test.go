package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const phase1Password = "long-test-password"

func phase1Request(t *testing.T, handler http.Handler, cookie *http.Cookie, method, path, body string, status int, code string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-TGD-CSRF", "1")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != status || (code != "" && !strings.Contains(w.Body.String(), fmt.Sprintf(`"code":%q`, code))) {
		t.Fatalf("%s %s: got %d %s, want %d %s", method, path, w.Code, w.Body, status, code)
	}
	return w
}

func phase1API(t *testing.T, database *db.DB, cfg *config.Config) (http.Handler, *http.Cookie) {
	t.Helper()
	cfg.DataDir = t.TempDir()
	cfg.Telegram.Backend = "fake"
	if cfg.Crypto.RequireUnlock {
		cfg.Crypto.KeyFile = cfg.DataDir + "/master.key"
	}
	handler, closeAPI := New(database, cfg, nil)
	t.Cleanup(func() { _ = closeAPI() })
	admin := phase1Request(t, handler, nil, "POST", "/api/setup/admin",
		`{"username":"owner","password":"`+phase1Password+`"}`, 201, "").Result().Cookies()[0]
	return handler, admin
}

func phase1SQL(t *testing.T, database *db.DB, query string, args ...any) {
	t.Helper()
	if _, err := database.ExecContext(t.Context(), database.Rebind(query), args...); err != nil {
		t.Fatal(err)
	}
}

func TestPhase1ChangePassword(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, admin := phase1API(t, database, &config.Config{})
		last := phase1Request(t, handler, nil, "POST", "/api/auth/login",
			`{"username":"owner","password":"`+phase1Password+`"}`, 200, "")
		if !strings.Contains(last.Body.String(), `"has_password":true`) {
			t.Errorf("missing password status in login response: %s", last.Body)
		}
		other := last.Result().Cookies()[0]
		phase1Request(t, handler, admin, "POST", "/api/auth/app-passwords", `{"label":"dav","password":"`+phase1Password+`"}`, 201, "")
		now := time.Now().UTC()
		phase1SQL(t, database, "INSERT INTO s3_credentials (id,user_id,label,secret_enc,created_at) VALUES ('access',1,'s3',?,?)", []byte{1}, now)

		const path = "/api/auth/password"
		const next = "new-long-test-password"
		change := func(current, password, code string, status int, errCode string) {
			t.Helper()
			phase1Request(t, handler, admin, "POST", path,
				fmt.Sprintf(`{"current_password":%q,"new_password":%q,"totp_code":%q}`, current, password, code), status, errCode)
		}
		change(phase1Password, "short", "", 400, "invalid_password")
		change("wrong-password", next, "", 403, "invalid_credentials")
		change(phase1Password, next, "", 204, "")
		phase1Request(t, handler, admin, "GET", "/api/auth/me", "", 200, "")
		phase1Request(t, handler, other, "GET", "/api/auth/me", "", 401, "unauthenticated")
		phase1Request(t, handler, nil, "POST", "/api/auth/login", `{"username":"owner","password":"`+phase1Password+`"}`, 401, "invalid_credentials")
		phase1Request(t, handler, nil, "POST", "/api/auth/login", `{"username":"owner","password":"`+next+`"}`, 200, "")
		for _, table := range []string{"application_passwords", "s3_credentials"} {
			var count int
			if err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
				t.Fatalf("%s: count %d, error %v", table, count, err)
			}
		}

		phase1SQL(t, database, "UPDATE users SET password_hash = '' WHERE id = 1")
		w := phase1Request(t, handler, admin, "GET", "/api/auth/me", "", 200, "")
		if !strings.Contains(w.Body.String(), `"has_password":false`) {
			t.Errorf("missing OIDC-only password status: %s", w.Body)
		}
		change(phase1Password, next, "", 400, "password_not_set")
	})
}

func TestPhase1ChangePasswordRequiresUnusedTOTP(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, admin := phase1API(t, database, &config.Config{})
		secret := []byte("01234567890123456789")
		at := time.Now()
		enrollment := webDAVTestCode(secret, at)
		code := webDAVTestCode(secret, at.Add(30*time.Second))
		phase1Request(t, handler, admin, "POST", "/api/auth/totp",
			fmt.Sprintf(`{"password":%q,"secret":"GAYTEMZUGU3DOOBZGAYTEMZUGU3DOOBZ","code":%q}`, phase1Password, enrollment), 204, "")
		change := func(current, password, code string, status int, errCode string) {
			t.Helper()
			phase1Request(t, handler, admin, "POST", "/api/auth/password",
				fmt.Sprintf(`{"current_password":%q,"new_password":%q,"totp_code":%q}`, current, password, code), status, errCode)
		}
		const next = "new-long-test-password"
		change(phase1Password, next, "", 401, "totp_required")
		change(phase1Password, next, "invalid", 403, "invalid_totp")
		change(phase1Password, next, enrollment, 403, "invalid_totp")
		change(phase1Password, next, code, 204, "")
		change(next, phase1Password, code, 403, "invalid_totp")
	})
}

func TestPhase1PasswordLoginPolicy(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		cfg := &config.Config{}
		cfg.OIDC.Enabled = true
		cfg.OIDC.DisablePasswordLogin = true
		handler, admin := phase1API(t, database, cfg)
		phase1Request(t, handler, admin, "POST", "/api/auth/password",
			`{"current_password":"long-test-password","new_password":"new-long-test-password"}`, 403, "password_login_disabled")
	})
}

func TestPhase1MeVaultStatus(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		cfg := &config.Config{Crypto: config.CryptoConfig{RequireUnlock: true}}
		handler, admin := phase1API(t, database, cfg)
		check := func(handler http.Handler, enabled, locked bool) {
			t.Helper()
			w := phase1Request(t, handler, admin, "GET", "/api/auth/me", "", 200, "")
			var result struct {
				User struct {
					RootID string `json:"root_id"`
				}
				Enabled *bool `json:"encryption_enabled"`
				Locked  *bool `json:"key_locked"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.User.RootID != "0" ||
				result.Enabled == nil || *result.Enabled != enabled || result.Locked == nil || *result.Locked != locked {
				t.Fatalf("vault status response: %s (%v)", w.Body, err)
			}
		}
		check(handler, false, false)
		phase1SQL(t, database, "INSERT INTO settings (key,value_json,updated_at) VALUES (?,'null',?)", encryptionSetting, time.Now().UTC())
		check(handler, false, false)
		phase1SQL(t, database, "DELETE FROM settings WHERE key = ?", encryptionSetting)
		const passphrase = `{"passphrase":"test-only-vault-passphrase"}`
		phase1Request(t, handler, admin, "POST", "/api/setup/encryption", passphrase, 200, "")
		check(handler, true, false)
		restarted, closeAPI := New(database, cfg, nil)
		defer closeAPI()
		check(restarted, true, true)
		phase1Request(t, restarted, admin, "POST", "/api/admin/unlock", passphrase, 204, "")
		check(restarted, true, false)
	})
}

func TestPhase1QueuedCopyReplacesMissingDedupSource(t *testing.T) {
	for _, failure := range []string{"database node", "Telegram message", "all sources", "paused replacement"} {
		t.Run(failure, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				s, storage := correctnessServer(t, database)
				content := []byte{1}
				var sources []int64
				var messages []int
				for _, name := range []string{"source-a", "source-b"} {
					u := correctnessUpload(t, s, name, 1)
					p := correctnessPart(t, s, u)
					if err := s.storeChunk(ctx, u, &p, 1, "owner", 0, 1, bytes.NewReader(content), func() {}); err != nil {
						t.Fatal(err)
					}
					n, err := s.finishUpload(ctx, u)
					if err != nil {
						t.Fatal(err)
					}
					id, err := strconv.ParseInt(n.ID, 10, 64)
					if err != nil {
						t.Fatal(err)
					}
					sources = append(sources, id)
					messages = append(messages, int(*p.Message))
				}
				h := contenthash.New()
				_, _ = h.Write(content)
				proof := h.Segments()[0]
				u, _, _, err := s.beginUpload(ctx, 1, uploadRequest{name: "copy", size: 1, mtime: time.Now().UTC(), expected: proof[:]})
				if err != nil || u.CopySource == nil || *u.CopySource != sources[0] {
					t.Fatalf("expected queued copy of source A: %+v, %v", u, err)
				}
				if failure == "database node" || failure == "paused replacement" {
					correctnessSQL(t, s, "DELETE FROM file_parts WHERE node_id = ?", sources[0])
					correctnessSQL(t, s, "DELETE FROM nodes WHERE id = ?", sources[0])
				} else {
					remove := messages[:1]
					if failure == "all sources" {
						remove = messages
					}
					if err := storage.DeleteMessages(ctx, tg.AccountID(1), 100, remove); err != nil {
						t.Fatal(err)
					}
				}
				pauseUntil := time.Now().UTC().Add(time.Hour)
				if failure == "paused replacement" {
					correctnessSQL(t, s, "UPDATE accounts SET paused_until = ? WHERE id = 1", pauseUntil)
				}
				job, err := s.jobs.Claim(ctx, "copy-test", []string{copyJob}, time.Minute)
				if err != nil || job == nil {
					t.Fatalf("claim queued copy: %+v, %v", job, err)
				}
				err = s.runCopy(ctx, job)
				if failure == "paused replacement" {
					var retry jobs.RetryAfter
					if !errors.As(err, &retry) || retry.At.Sub(pauseUntil).Abs() > time.Millisecond {
						t.Fatalf("expected to wait for the replacement account: %v", err)
					}
					correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL WHERE id = 1")
					err = s.runCopy(ctx, job)
				}
				if failure == "all sources" {
					if _, ok := err.(jobs.Permanent); !ok {
						t.Fatalf("expected exhausted sources to fail permanently: %v", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					updated, err := s.uploadByID(ctx, 1, u.ID)
					if err != nil || updated.State != "completed" || updated.CopySource == nil || *updated.CopySource != sources[1] {
						t.Fatalf("copy did not complete using source B: %+v, %v", updated, err)
					}
					n, err := s.completedNode(ctx, updated)
					if err != nil || n.Name != "copy" || n.Size != 1 {
						t.Fatalf("missing copied file: %+v, %v", n, err)
					}
				}
			})
		})
	}
}

func TestPhase1DeleteUser(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, admin := phase1API(t, database, &config.Config{})
		remove := func(id string, status int, code string) {
			t.Helper()
			phase1Request(t, handler, admin, "DELETE", "/api/admin/users/"+id, "", status, code)
		}
		remove("bad", 400, "invalid_id")
		remove("1", 400, "cannot_delete_self")
		remove("2", 404, "not_found")
		phase1Request(t, handler, admin, "POST", "/api/admin/users", `{"username":"other","password":"other-test-password","role":"user"}`, 201, "")
		cookie := phase1Request(t, handler, nil, "POST", "/api/auth/login", `{"username":"other","password":"other-test-password"}`, 200, "").Result().Cookies()[0]
		phase1Request(t, handler, cookie, "DELETE", "/api/admin/users/1", "", 403, "forbidden")
		phase1Request(t, handler, cookie, "POST", "/api/nodes", `{"parent_id":"0","name":"Real top-level folder"}`, 201, "")
		remove("2", 409, "user_in_use")
		phase1SQL(t, database, "DELETE FROM nodes WHERE user_id = 2")
		now := time.Now().UTC()
		phase1SQL(t, database, "INSERT INTO channels (telegram_id,owner_user_id,active,created_at) VALUES (100,2,FALSE,?)", now)
		remove("2", 409, "user_in_use")
		phase1SQL(t, database, "UPDATE channels SET owner_user_id = 1 WHERE telegram_id = 100")
		var uploadID int64
		query := database.Rebind(`INSERT INTO upload_sessions (uid,user_id,name,size,mtime,state,created_at,updated_at,expires_at)
			VALUES ('00000000000000000000000000000001',2,'upload',1,?,'uploading',?,?,?) RETURNING id`)
		if err := database.QueryRowContext(t.Context(), query, now, now, now, now.Add(time.Hour)).Scan(&uploadID); err != nil {
			t.Fatal(err)
		}
		remove("2", 409, "user_in_use")
		phase1SQL(t, database, "UPDATE upload_sessions SET state = 'completed' WHERE id = ?", uploadID)
		phase1SQL(t, database, `INSERT INTO upload_parts (upload_id,part_no,tg_file_id,pieces_total,plain_offset,plain_size,stored_size)
			VALUES (?,1,1,1,0,1,1)`, uploadID)
		phase1SQL(t, database, "INSERT INTO invites (token_hash,role,created_at,expires_at,used_by) VALUES ('used','user',?,?,2)", now, now.Add(time.Hour))
		phase1SQL(t, database, "INSERT INTO user_oidc_identities (user_id,issuer,subject,created_at) VALUES (2,'test','subject',?)", now)
		remove("2", 204, "")
		phase1Request(t, handler, cookie, "GET", "/api/auth/me", "", 401, "unauthenticated")
		for _, table := range []string{"upload_parts", "upload_sessions", "invites", "user_oidc_identities"} {
			var count int
			if err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
				t.Fatalf("%s: count %d, error %v", table, count, err)
			}
		}
		remove("2", 404, "not_found")
	})
}

func TestPhase1DeleteChannel(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, admin := phase1API(t, database, &config.Config{})
		remove := func(id string, status int, code string) {
			t.Helper()
			phase1Request(t, handler, admin, "DELETE", "/api/admin/channels/"+id, "", status, code)
		}
		remove("bad", 400, "invalid_id")
		remove("1", 404, "not_found")
		now := time.Now().UTC()
		phase1SQL(t, database, "INSERT INTO channels (telegram_id,owner_user_id,active,created_at,vault_sending) VALUES (100,1,FALSE,?,TRUE)", now)
		remove("1", 409, "channel_in_use")
		phase1SQL(t, database, "UPDATE channels SET vault_sending=FALSE WHERE id=1")
		phase1SQL(t, database, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
		phase1SQL(t, database, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (1,1,TRUE)")
		phase1SQL(t, database, `INSERT INTO nodes (uid,user_id,name,kind,size,created_at,modified_at)
			VALUES ('00000000000000000000000000000001',1,'stored','file',1,?,?)`, now, now)
		phase1SQL(t, database, `INSERT INTO file_parts (node_id,part_no,channel_id,message_id,plain_offset,plain_size,stored_size,part_hash)
			VALUES (1,1,1,1,0,1,1,'test')`)
		remove("1", 409, "channel_in_use")
		phase1SQL(t, database, "DELETE FROM file_parts WHERE channel_id=1")
		phase1SQL(t, database, `INSERT INTO upload_sessions (uid,user_id,name,size,mtime,state,created_at,updated_at,expires_at)
			VALUES ('00000000000000000000000000000002',1,'upload',1,?,'uploading',?,?,?)`, now, now, now, now.Add(time.Hour))
		phase1SQL(t, database, `INSERT INTO upload_parts (upload_id,part_no,tg_file_id,pieces_total,channel_id,plain_offset,plain_size,stored_size)
			VALUES (1,1,1,1,1,0,1,1)`)
		remove("1", 409, "channel_in_use")
		phase1SQL(t, database, "UPDATE upload_sessions SET state = 'completed' WHERE id=1")
		remove("1", 204, "")
		remove("1", 404, "not_found")
		for _, table := range []string{"account_channels", "upload_parts"} {
			var count int
			if err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
				t.Fatalf("%s: count %d, error %v", table, count, err)
			}
		}
		var state string
		if err := database.QueryRowContext(t.Context(), "SELECT state FROM upload_sessions WHERE id=1").Scan(&state); err != nil || state != "completed" {
			t.Fatalf("completed upload removed: %q, %v", state, err)
		}
	})
}

func TestPhase1CopyReplansAfterPartialSend(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		store := func(name string, content []byte) (*node, uploadPart) {
			t.Helper()
			u := correctnessUpload(t, s, name, int64(len(content)))
			p := correctnessPart(t, s, u)
			if err := s.storeChunk(ctx, u, &p, 1, "owner", 0, u.Size, bytes.NewReader(content), func() {}); err != nil {
				t.Fatal(err)
			}
			n, err := s.finishUpload(ctx, u)
			if err != nil || n == nil {
				t.Fatalf("store %s: %+v, %v", name, n, err)
			}
			return n, p
		}
		// Build a small two-part source by combining two real fake-Telegram
		// uploads. The replacement stores the same content in one document.
		a, _ := store("first", []byte{1})
		second, lost := store("second", []byte{2})
		b, _ := store("replacement", []byte{1, 2})
		correctnessSQL(t, s, `UPDATE file_parts SET node_id = ?, part_no = 2, plain_offset = 1
			WHERE node_id = ?`, a.ID, second.ID)
		correctnessSQL(t, s, "UPDATE nodes SET size = 2, content_hash = (SELECT content_hash FROM nodes WHERE id = ?) WHERE id = ?", b.ID, a.ID)
		if err := storage.DeleteMessages(ctx, 1, 100, []int{int(*lost.Message)}); err != nil {
			t.Fatal(err)
		}
		h := contenthash.New()
		_, _ = h.Write([]byte{1, 2})
		proof := h.Segments()[0]
		u, _, _, err := s.beginUpload(ctx, 1, uploadRequest{name: "copy", size: 2, mtime: time.Now().UTC(), expected: proof[:]})
		if err != nil || u.CopySource == nil || strconv.FormatInt(*u.CopySource, 10) != a.ID {
			t.Fatalf("copy not queued from multipart source: %+v, %v", u, err)
		}
		job, err := s.jobs.Claim(ctx, "copy-test", []string{copyJob}, time.Minute)
		if err != nil || job == nil {
			t.Fatalf("claim copy: %+v, %v", job, err)
		}
		storage.FailNext("DeleteMessages", tg.ErrForbidden)
		if err := s.runCopy(ctx, job); err != nil {
			t.Fatalf("cleanup blocked the replacement copy: %v", err)
		}
		parts, err := s.uploadParts(ctx, u.ID)
		if err != nil || len(parts) != 1 || parts[0].Size != 2 || parts[0].Message == nil {
			t.Fatalf("copy retained old part plan: %+v, %v", parts, err)
		}
		var abandoned int
		if err := database.QueryRowContext(ctx, `SELECT p.message_id FROM upload_parts p
			JOIN upload_sessions u ON p.upload_id = u.id WHERE u.state = 'cancelled'`).Scan(&abandoned); err != nil {
			t.Fatalf("partial send was not recorded for cleanup: %v", err)
		}
		if err := s.expireUploads(ctx, nil); err == nil {
			t.Fatal("expected interrupted cleanup to remain retryable")
		}
		if err := s.expireUploads(ctx, nil); err != nil {
			t.Fatalf("retry cleanup: %v", err)
		}
		messages, err := storage.GetMessages(ctx, 1, 100, []int{abandoned, int(*parts[0].Message)})
		if err != nil || len(messages) != 1 || messages[0].Ref.MessageID != int(*parts[0].Message) {
			t.Fatalf("cleanup must remove only the abandoned post: %+v, %v", messages, err)
		}
	})
}
