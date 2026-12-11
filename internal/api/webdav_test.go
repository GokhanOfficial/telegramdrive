package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestWebDAV(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		dir := t.TempDir()
		cfg := &config.Config{DataDir: dir, Telegram: config.TelegramConfig{Backend: "fake"},
			Crypto: config.CryptoConfig{KeyFile: filepath.Join(dir, "master.key")},
			Spool:  config.SpoolConfig{Enabled: true, Dir: dir, MaxBytes: 2 << 20}}
		handler, closeAPI := New(database, cfg, nil)
		t.Cleanup(func() { _ = closeAPI() })
		call := func(req *http.Request, want int) *httptest.ResponseRecorder {
			t.Helper()
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if out.Code != want {
				t.Fatalf("%s %s: got %d, want %d: %s", req.Method, req.URL, out.Code, want, out.Body)
			}
			return out
		}
		api := func(method, path, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("X-TGD-CSRF", "1")
			if cookie != nil {
				req.AddCookie(cookie)
			}
			return call(req, want)
		}
		admin := api("POST", "/api/setup/admin", `{"username":"owner","password":"long-test-password"}`, nil, 201).Result().Cookies()[0]
		api("POST", "/api/setup/encryption", `{"passphrase":"test-only-vault-passphrase"}`, admin, 200)
		api("POST", "/api/admin/accounts", `{"kind":"bot","token":"offline-test-token","label":"Dev"}`, admin, 201)
		api("POST", "/api/admin/channels", `{"owner_user_id":"1","telegram_id":100}`, admin, 201)
		for deadline := time.Now().Add(8 * time.Second); ; {
			var published bool
			err := database.QueryRowContext(t.Context(), "SELECT is_vault_published FROM channels WHERE telegram_id=100").Scan(&published)
			if err != nil {
				t.Fatal(err)
			}
			if published {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("vault not published")
			}
			time.Sleep(50 * time.Millisecond)
		}
		api("POST", "/api/admin/users", `{"username":"other","password":"other-test-password","role":"user"}`, admin, 201)
		other := api("POST", "/api/auth/login", `{"username":"other","password":"other-test-password"}`, nil, 200).Result().Cookies()[0]
		dav := func(method, path, username, password string, body io.Reader, headers map[string]string, want int) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, "/webdav/"+path, body)
			req.SetBasicAuth(username, password)
			for key, value := range headers {
				req.Header.Set(key, value)
			}
			return call(req, want)
		}
		dav("PROPFIND", "", "owner", "long-test-password", nil, nil, 401)
		issue := func(cookie *http.Cookie, password string) (id, secret string) {
			t.Helper()
			out := api("POST", "/api/auth/app-passwords", fmt.Sprintf(`{"label":"rclone","password":%q}`, password), cookie, 201)
			var credential struct{ ID, Password string }
			if json.Unmarshal(out.Body.Bytes(), &credential) != nil || credential.ID == "" || credential.Password == "" {
				t.Fatalf("invalid application credential response: %s", out.Body)
			}
			return credential.ID, credential.Password
		}
		id, secret := issue(admin, "long-test-password")
		otherID, otherSecret := issue(other, "other-test-password")
		list := api("GET", "/api/auth/app-passwords", "", admin, 200)
		if strings.Contains(list.Body.String(), secret) || strings.Contains(list.Body.String(), otherID) {
			t.Fatal("credential listing disclosed private data")
		}
		api("DELETE", "/api/auth/app-passwords/"+id, "", other, 404)
		dav("OPTIONS", "", "owner", secret, nil, nil, 200)
		dav("MKCOL", "My%20files", "owner", secret, nil, nil, 201)
		dav("MKCOL", "missing/child", "owner", secret, nil, nil, 409)
		key := "My%20files/100%25%20%26.bin"
		data := bytes.Repeat([]byte("abcdef"), 100000)
		dav("PUT", key, "owner", secret, struct{ io.Reader }{bytes.NewReader(data)}, nil, 201)
		listing := dav("PROPFIND", "My%20files/", "owner", secret, nil, map[string]string{"Depth": "1"}, 207)
		var parsed struct {
			Responses []davResponse `xml:"DAV: response"`
		}
		if err := xml.Unmarshal(listing.Body.Bytes(), &parsed); err != nil || len(parsed.Responses) != 2 {
			t.Fatalf("invalid list response: %v: %s", err, listing.Body)
		}
		href, err := url.PathUnescape(parsed.Responses[1].Href)
		if err != nil || href != "/webdav/My files/100% &.bin" {
			t.Fatalf("incorrect escaped file URL: %q", parsed.Responses[1].Href)
		}
		dav("GET", key, "other", otherSecret, nil, nil, 404)
		dav("HEAD", key, "owner", secret, nil, nil, 200)
		out := dav("GET", key, "owner", secret, nil, map[string]string{"Range": "bytes=511997-512005"}, 206)
		if !bytes.Equal(out.Body.Bytes(), data[511997:512006]) {
			t.Fatal("incorrect decrypted range")
		}
		dav("PUT", key, "owner", secret, strings.NewReader("blocked"), map[string]string{"If-None-Match": "*"}, 412)
		dav("PUT", key, "owner", secret, struct{ io.Reader }{io.LimitReader(zeroReader{}, 2<<20+1)}, nil, 507)
		short := httptest.NewRequest("PUT", "/webdav/"+key, strings.NewReader("short"))
		short.ContentLength = 10
		short.SetBasicAuth("owner", secret)
		call(short, 400)
		if body := dav("GET", key, "owner", secret, nil, nil, 200).Body.Bytes(); !bytes.Equal(body, data) {
			t.Fatal("failed PUT changed the destination")
		}
		dav("PUT", key, "owner", secret, strings.NewReader("replacement"), nil, 204)
		dav("COPY", key, "owner", secret, nil, map[string]string{"Destination": "http://elsewhere.invalid/webdav/copy"}, 502)
		dav("COPY", key, "owner", secret, nil, map[string]string{"Destination": "/webdav/copy"}, 201)
		dav("MOVE", "/copy", "owner", secret, nil, map[string]string{"Destination": "/webdav/moved"}, 400)
		dav("MOVE", "copy", "owner", secret, nil, map[string]string{"Destination": "/webdav/moved"}, 201)
		if body := dav("GET", "moved", "owner", secret, nil, nil, 200).Body.String(); body != "replacement" {
			t.Fatalf("incorrect copied content: %q", body)
		}
		dav("COPY", "My%20files", "owner", secret, nil, map[string]string{"Destination": "/webdav/tree", "Depth": "0"}, 201)
		dav("GET", "tree/100%25%20%26.bin", "owner", secret, nil, nil, 404)
		dav("COPY", "My%20files", "owner", secret, nil, map[string]string{"Destination": "/webdav/tree", "Overwrite": "F"}, 412)
		dav("COPY", "My%20files", "owner", secret, nil, map[string]string{"Destination": "/webdav/tree"}, 204)
		dav("GET", "tree/100%25%20%26.bin", "owner", secret, nil, nil, 200)
		dav("MOVE", "tree", "owner", secret, nil, map[string]string{"Destination": "/webdav/tree/sub"}, 409)
		dav("COPY", "moved", "owner", secret, nil, map[string]string{"Destination": "/webdav/" + key}, 204)
		t.Run("rclone", func(t *testing.T) {
			testRcloneWebDAV(t, handler, secret)
		})
		api("PATCH", "/api/admin/users/1", `{"quota_bytes":0}`, admin, 200)
		dav("PUT", "quota", "owner", secret, strings.NewReader("over quota"), nil, 507)
		dav("GET", "quota", "owner", secret, nil, nil, 404)
		dav("DELETE", "My%20files", "owner", secret, nil, nil, 204)
		dav("GET", key, "owner", secret, nil, nil, 404)
		api("PATCH", "/api/admin/users/2", `{"disabled":true}`, admin, 200)
		dav("PROPFIND", "", "other", otherSecret, nil, nil, 401)
		api("DELETE", "/api/auth/app-passwords/"+id, "", admin, 204)
		dav("PROPFIND", "", "owner", secret, nil, nil, 401)
		_, preTOTP := issue(admin, "long-test-password")
		totpSecret := []byte("test-only-totp-key!!!")
		now := time.Now()
		encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(totpSecret)
		api("POST", "/api/auth/totp", fmt.Sprintf(`{"password":"long-test-password","secret":%q,"code":%q}`,
			encoded, webDAVTestCode(totpSecret, now)), admin, 204)
		dav("OPTIONS", "", "owner", preTOTP, nil, nil, 401)
		api("POST", "/api/auth/app-passwords", `{"label":"totp","password":"long-test-password"}`, admin, 403)
		withCode := fmt.Sprintf(`{"label":"totp","password":"long-test-password","totp_code":%q}`, webDAVTestCode(totpSecret, now.Add(30*time.Second)))
		minted := api("POST", "/api/auth/app-passwords", withCode, admin, 201)
		api("POST", "/api/auth/app-passwords", withCode, admin, 403)
		var secondFactor struct{ Password string }
		if err := json.Unmarshal(minted.Body.Bytes(), &secondFactor); err != nil || secondFactor.Password == "" {
			t.Fatal("application credential missing")
		}
		dav("OPTIONS", "", "owner", secondFactor.Password, nil, nil, 200)
	})
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func webDAVTestCode(secret []byte, at time.Time) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(at.Unix()/30))
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write(counter[:])
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(digest[offset:])&0x7fffffff)%1_000_000)
}

func testRcloneWebDAV(t *testing.T, handler http.Handler, testPassword string) {
	t.Helper()
	rclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone executable unavailable")
	}
	var copied, moved, ranged, chunked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "COPY":
			copied.Store(true)
		case "MOVE":
			moved.Store(true)
		case http.MethodGet:
			if r.Header.Get("Range") != "" {
				ranged.Store(true)
			}
		case http.MethodPut:
			if r.ContentLength < 0 {
				chunked.Store(true)
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	obscure := exec.CommandContext(ctx, rclone, "--config", "/dev/null", "obscure", "-")
	obscure.Stdin = strings.NewReader(testPassword + "\n")
	password, err := obscure.Output()
	if err != nil {
		t.Fatalf("rclone obscure: %v", err)
	}
	run := func(input []byte, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, rclone, args...)
		cmd.Env = []string{
			"RCLONE_CONFIG=/dev/null", "RCLONE_CONFIG_TGDTEST_TYPE=webdav", "RCLONE_CONFIG_TGDTEST_URL=" + server.URL + "/webdav/",
			"RCLONE_CONFIG_TGDTEST_VENDOR=other", "RCLONE_CONFIG_TGDTEST_USER=owner",
			"RCLONE_CONFIG_TGDTEST_PASS=" + strings.TrimSpace(string(password)), "RCLONE_RETRIES=1", "RCLONE_LOW_LEVEL_RETRIES=1"}
		cmd.Stdin = bytes.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			var stderr []byte
			if exit, ok := err.(*exec.ExitError); ok {
				stderr = exit.Stderr
			}
			t.Fatalf("rclone %v: %v: %s", args, err, stderr)
		}
		return out
	}
	remote := "tgdtest:rclone space"
	run(nil, "mkdir", remote)
	content := bytes.Repeat([]byte("rclone transport\n"), 10000)
	local := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(local, content, 0600); err != nil {
		t.Fatal(err)
	}
	run(nil, "copyto", local, remote+"/100% &.bin")
	run(content, "rcat", remote+"/stream.bin", "--streaming-upload-cutoff", "1")
	// rclone may stage stdin to determine its size. Exercise an actual
	// HTTP/1.1 chunked request as well, then read its result with rclone.
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/webdav/rclone%20space/chunked.bin",
		io.NopCloser(bytes.NewReader(content)))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("owner", testPassword)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("chunked HTTP PUT: %s", resp.Status)
	}
	if got := run(nil, "cat", remote+"/chunked.bin"); !bytes.Equal(got, content) {
		t.Fatal("rclone read of chunked upload returned incorrect data")
	}
	if list := string(run(nil, "lsf", remote)); !strings.Contains(list, "100% &.bin\n") || !strings.Contains(list, "stream.bin\n") {
		t.Fatalf("rclone list: %q", list)
	}
	if got := run(nil, "cat", remote+"/stream.bin", "--offset", "65533", "--count", "15"); !bytes.Equal(got, content[65533:65548]) {
		t.Fatal("rclone range returned incorrect data")
	}
	run(nil, "moveto", remote+"/100% &.bin", remote+"/moved.bin")
	run(nil, "copyto", remote+"/moved.bin", remote+"/copied.bin")
	if got := run(nil, "cat", remote+"/copied.bin"); !bytes.Equal(got, content) {
		t.Fatal("rclone copy returned incorrect data")
	}
	for _, name := range []string{"moved.bin", "copied.bin", "stream.bin", "chunked.bin"} {
		run(nil, "deletefile", remote+"/"+name)
	}
	run(nil, "rmdir", remote)
	if !copied.Load() || !moved.Load() || !ranged.Load() || !chunked.Load() {
		t.Fatalf("loopback requests did not exercise COPY (%v), MOVE (%v), Range (%v) and chunked PUT (%v)",
			copied.Load(), moved.Load(), ranged.Load(), chunked.Load())
	}
}

func TestWebDAVRejectsInvalidUTF8Paths(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, admin := phase1API(t, database, &config.Config{})
		issued := phase1Request(t, handler, admin, "POST", "/api/auth/app-passwords",
			`{"label":"dav","password":"`+phase1Password+`"}`, 201, "")
		var credential struct{ Password string }
		if err := json.Unmarshal(issued.Body.Bytes(), &credential); err != nil || credential.Password == "" {
			t.Fatalf("invalid application password response: %v", err)
		}
		dav := func(method, path, destination string, status int) {
			t.Helper()
			request := httptest.NewRequest(method, path, nil)
			request.SetBasicAuth("owner", credential.Password)
			request.Header.Set("Depth", "0")
			if destination != "" {
				request.Header.Set("Destination", destination)
			}
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, request)
			if out.Code != status {
				t.Fatalf("%s %s, Destination %q: got %d, want %d: %s", method, path, destination, out.Code, status, out.Body)
			}
		}
		dav("MKCOL", "/webdav/source", "", 201)
		for _, invalid := range []string{"/webdav/%ff", "/webdav/%c3%28", "/webdav/Reklams%8dz.pdf"} {
			for _, method := range []string{"PROPFIND", "GET", "PUT", "MKCOL", "DELETE"} {
				dav(method, invalid, "", 400)
			}
			for _, method := range []string{"COPY", "MOVE"} {
				dav(method, invalid, "/webdav/valid", 400)
				dav(method, "/webdav/source", invalid, 400)
			}
		}
		dav("PROPFIND", "/webdav/source", "", 207)
	})
}
