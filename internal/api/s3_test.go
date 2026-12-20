package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

type s3TestKey struct {
	ID     string `json:"id"`
	Secret string `json:"secret_access_key"`
}

func (k s3TestKey) sign(r *http.Request, payload string) {
	stamp := time.Now().UTC().Format("20060102T150405Z")
	scope := stamp[:8] + "/us-east-1/s3/aws4_request"
	digest := sha256.Sum256([]byte(payload))
	hash := hex.EncodeToString(digest[:])
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Content-Sha256", hash)
	names := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	for name := range r.Header {
		name = strings.ToLower(name)
		if (name == "content-md5" || strings.HasPrefix(name, "x-amz-")) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	signed := strings.Join(names, ";")
	headers := ""
	for _, name := range names {
		value := r.Header.Get(name)
		if name == "host" {
			value = r.Host
		}
		headers += name + ":" + value + "\n"
	}
	query := strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20")
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), query, headers, signed, hash}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	key := []byte("AWS4" + k.Secret)
	for _, value := range []string{stamp[:8], "us-east-1", "s3", "aws4_request",
		"AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(sum[:])} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(value))
		key = mac.Sum(nil)
	}
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+k.ID+"/"+scope+", SignedHeaders="+signed+", Signature="+hex.EncodeToString(key))
}

func TestS3Credentials(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, closeAPI := New(database, &config.Config{DataDir: t.TempDir(), Telegram: config.TelegramConfig{Backend: "fake"}}, nil)
		t.Cleanup(func() { _ = closeAPI() })
		call := func(method, path, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("X-TGD-CSRF", "1")
			if cookie != nil {
				req.AddCookie(cookie)
			}
			return s3Expect(t, handler, req, want)
		}
		admin := call("POST", "/api/setup/admin", `{"username":"owner","password":"long-test-password"}`, nil, 201).Result().Cookies()[0]
		call("POST", "/api/admin/users", `{"username":"other","password":"other-test-password","role":"user"}`, admin, 201)
		other := call("POST", "/api/auth/login", `{"username":"other","password":"other-test-password"}`, nil, 200).Result().Cookies()[0]
		call("POST", "/api/auth/s3-credentials", `{"label":"rclone","password":"invalid"}`, admin, 403)
		out := call("POST", "/api/auth/s3-credentials", `{"label":"rclone","password":"long-test-password"}`, admin, 201)
		var key s3TestKey
		if err := json.Unmarshal(out.Body.Bytes(), &key); err != nil || key.ID == "" || key.Secret == "" {
			t.Fatalf("credential response missing fields: %v", err)
		}
		list := call("GET", "/api/auth/s3-credentials", "", admin, 200)
		if !strings.Contains(list.Body.String(), key.ID) || strings.Contains(list.Body.String(), key.Secret) {
			t.Fatal("credential listing has incorrect fields")
		}
		list = call("GET", "/api/auth/s3-credentials", "", other, 200)
		if strings.Contains(list.Body.String(), key.ID) {
			t.Fatal("credential listing crossed owner boundary")
		}
		call("DELETE", "/api/auth/s3-credentials/"+key.ID, "", other, 404)
		req := httptest.NewRequest("HEAD", "/s3/drive", nil)
		s3Expect(t, handler, req, 403)
		key.sign(req, "")
		s3Expect(t, handler, req, 200)
		var sealed []byte
		if err := database.QueryRowContext(t.Context(), database.Rebind(
			"SELECT secret_enc FROM s3_credentials WHERE id = ?"), key.ID).Scan(&sealed); err != nil ||
			len(sealed) <= len(key.Secret) || bytes.Contains(sealed, []byte(key.Secret)) {
			t.Fatalf("credential was not sealed: %v", err)
		}
		call("DELETE", "/api/auth/s3-credentials/"+key.ID, "", admin, 204)
		s3Expect(t, handler, req, 403)

		out = call("POST", "/api/auth/s3-credentials", `{"label":"pre-totp","password":"long-test-password"}`, admin, 201)
		if err := json.Unmarshal(out.Body.Bytes(), &key); err != nil {
			t.Fatal(err)
		}
		key.sign(req, "")
		now := time.Now()
		secret := []byte("s3-test-totp-phrase!!")
		encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
		call("POST", "/api/auth/totp", fmt.Sprintf(`{"password":"long-test-password","secret":%q,"code":%q}`,
			encoded, webDAVTestCode(secret, now)), admin, 204)
		s3Expect(t, handler, req, 403)
		call("POST", "/api/auth/s3-credentials", `{"label":"totp","password":"long-test-password"}`, admin, 403)
		withCode := fmt.Sprintf(`{"label":"totp","password":"long-test-password","totp_code":%q}`, webDAVTestCode(secret, now.Add(30*time.Second)))
		call("POST", "/api/auth/s3-credentials", withCode, admin, 201)
		call("POST", "/api/auth/app-passwords", withCode, admin, 403)
	})
}

func s3Expect(t *testing.T, handler http.Handler, r *http.Request, want int) *httptest.ResponseRecorder {
	t.Helper()
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, r)
	if out.Code != want {
		t.Fatalf("%s %s: got %d, want %d: %s", r.Method, r.URL, out.Code, want, out.Body)
	}
	return out
}

type s3Fixture struct {
	handler http.Handler
	key     s3TestKey
	cfg     *config.Config
	stop    func() error
}

func newS3Fixture(t *testing.T, database *db.DB) s3Fixture {
	t.Helper()
	return newS3FixtureSpool(t, database, true)
}

func newS3FixtureSpool(t *testing.T, database *db.DB, spool bool) s3Fixture {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir, Telegram: config.TelegramConfig{Backend: "fake"},
		Crypto: config.CryptoConfig{KeyFile: filepath.Join(dir, "master.key")},
		Spool:  config.SpoolConfig{Enabled: spool, Dir: dir, MaxBytes: 24 << 20}}
	handler, stop := New(database, cfg, nil)
	var cookie *http.Cookie
	call := func(path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("X-TGD-CSRF", "1")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		return s3Expect(t, handler, r, want)
	}
	cookie = call("/api/setup/admin", `{"username":"owner","password":"long-test-password"}`, 201).Result().Cookies()[0]
	call("/api/setup/encryption", `{"passphrase":"test-only-vault-passphrase"}`, 200)
	call("/api/admin/accounts", `{"kind":"bot","token":"offline-test-token","label":"Dev"}`, 201)
	call("/api/admin/channels", `{"owner_user_id":"1","telegram_id":100}`, 201)
	for deadline := time.Now().Add(8 * time.Second); ; {
		var published bool
		if err := database.QueryRowContext(t.Context(), "SELECT is_vault_published FROM channels WHERE telegram_id=100").Scan(&published); err != nil {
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
	out := call("/api/auth/s3-credentials", `{"label":"rclone","password":"long-test-password"}`, 201)
	var key s3TestKey
	if err := json.Unmarshal(out.Body.Bytes(), &key); err != nil {
		t.Fatal(err)
	}
	return s3Fixture{handler, key, cfg, stop}
}

func (f s3Fixture) signed(t *testing.T, method, path, actual, signed string, headers map[string]string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/s3/drive"+path, strings.NewReader(actual))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	f.key.sign(r, signed)
	return s3Expect(t, f.handler, r, want)
}

func TestS3Objects(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3Fixture(t, database)
		t.Cleanup(func() { _ = f.stop() })
		signed := f.signed
		signed(t, "PUT", "/nested/bad", "bad", "old", nil, 400)
		signed(t, "GET", "/nested/", "", "", nil, 404)
		key := "/nested/%C3%A9%20%2B.txt"
		const etag = `"e80b5017098950fc58aad83c8c14978e"`
		if got := signed(t, "PUT", key, "abcdef", "abcdef", nil, 200).Header().Get("ETag"); got != etag {
			t.Fatalf("unexpected ETag %q", got)
		}
		signed(t, "PUT", key, "fail", "okay", nil, 400)
		signed(t, "PUT", key, "", "nonempty", nil, 400)
		signed(t, "PUT", key, "wrong", "wrong", map[string]string{"Content-MD5": "1B2M2Y8AsgTpgAmY7PhCfg=="}, 400)
		out := signed(t, "GET", key, "", "", map[string]string{"Range": "bytes=2-4"}, 206)
		if out.Body.String() != "cde" || out.Header().Get("Content-Range") != "bytes 2-4/6" {
			t.Fatal(out.Result())
		}
		signed(t, "HEAD", key, "", "", nil, 200)
		var encrypted bool
		if err := database.QueryRowContext(t.Context(), "SELECT encrypted FROM nodes WHERE kind = 'file'").Scan(&encrypted); err != nil || !encrypted {
			t.Fatalf("S3 object did not use drive encryption: %v", err)
		}
		signed(t, "PUT", key, "no", "no", map[string]string{"If-None-Match": "*"}, 412)
		signed(t, "PUT", "/copied", "", "tampered", map[string]string{"X-Amz-Copy-Source": "drive" + key}, 400)
		signed(t, "HEAD", "/copied", "", "", nil, 404)
		signed(t, "PUT", "/copied", "", "", map[string]string{"X-Amz-Copy-Source": "drive" + key}, 200)
		out = signed(t, "GET", "/copied", "", "", nil, 200)
		if out.Body.String() != "abcdef" || out.Header().Get("ETag") != etag {
			t.Fatalf("copied object: body=%q etag=%q", out.Body.String(), out.Header().Get("ETag"))
		}
		signed(t, "PUT", "/empty", "", "", nil, 200)
		signed(t, "DELETE", "/copied", "", "tampered", nil, 400)
		signed(t, "HEAD", "/copied", "", "", nil, 200)
		signed(t, "DELETE", "/copied", "", "", nil, 204)
		signed(t, "HEAD", "/copied", "", "", nil, 404)
		signed(t, "DELETE", "/nested", "", "", nil, 204)
		signed(t, "HEAD", key, "", "", nil, 200)
		signed(t, "PUT", "/empty?acl=", "", "", nil, 501)
		signed(t, "GET", "?list-type=2&continuation-token=invalid", "", "", nil, 400)
		out = signed(t, "GET", "?list-type=2&delimiter=%2F&max-keys=1", "", "", nil, 200)
		var page struct {
			Truncated bool     `xml:"IsTruncated"`
			Token     string   `xml:"NextContinuationToken"`
			Keys      []string `xml:"Contents>Key"`
			Prefixes  []string `xml:"CommonPrefixes>Prefix"`
		}
		if err := xml.Unmarshal(out.Body.Bytes(), &page); err != nil || !page.Truncated || len(page.Keys) != 1 || page.Keys[0] != "empty" || page.Token == "" {
			t.Fatal(out.Body.String(), err)
		}
		out = signed(t, "GET", "?list-type=2&delimiter=%2F&max-keys=1&continuation-token="+url.QueryEscape(page.Token), "", "", nil, 200)
		page.Keys, page.Prefixes = nil, nil
		if err := xml.Unmarshal(out.Body.Bytes(), &page); err != nil || page.Truncated || len(page.Prefixes) != 1 || page.Prefixes[0] != "nested/" {
			t.Fatal(out.Body.String(), err)
		}
		signed(t, "PUT", "/nested!", "", "", nil, 200)
		signed(t, "PUT", "/nested/z", "", "", nil, 200)
		out = signed(t, "GET", "?prefix=nested&max-keys=2", "", "", nil, 200)
		page.Keys = nil
		if err := xml.Unmarshal(out.Body.Bytes(), &page); err != nil || !page.Truncated ||
			!slices.Equal(page.Keys, []string{"nested!", "nested/"}) {
			t.Fatal(out.Body.String(), err)
		}
		out = signed(t, "GET", "?prefix=nested&marker=nested%2F&max-keys=2", "", "", nil, 200)
		page.Keys = nil
		if err := xml.Unmarshal(out.Body.Bytes(), &page); err != nil || page.Truncated ||
			!slices.Equal(page.Keys, []string{"nested/z", "nested/é +.txt"}) {
			t.Fatal(out.Body.String(), err)
		}
		deletion := "<Delete><Object><Key>nested!</Key></Object><Object><Key>nested/</Key></Object></Delete>"
		signed(t, "POST", "?delete=", deletion, "", nil, 400)
		out = signed(t, "POST", "?delete=", deletion, deletion, nil, 200)
		if !strings.Contains(out.Body.String(), "<Deleted><Key>nested!</Key></Deleted>") ||
			!strings.Contains(out.Body.String(), "<Code>Conflict</Code>") {
			t.Fatal(out.Body.String())
		}
		signed(t, "HEAD", key, "", "", nil, 200)
	})
}

// Known-length PUTs stream without the spool. A body that fails its signed
// SHA-256 or Content-MD5 at EOF must not post any media to the channel.
func TestS3StreamingPutVerifiesBeforePosting(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3FixtureSpool(t, database, false)
		t.Cleanup(func() { _ = f.stop() })
		posted := func() int64 {
			t.Helper()
			var n int64
			if err := database.QueryRowContext(t.Context(), "SELECT COALESCE(SUM(message_count), 0) FROM channels").Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		payload := strings.Repeat("0123456789abcdef", 96<<10) // 1.5 MiB: three pieces
		before := posted()
		f.signed(t, "PUT", "/dir/bad-sha", payload[:len(payload)-1]+"X", payload, nil, 400)
		sum := md5.Sum([]byte("other"))
		f.signed(t, "PUT", "/dir/bad-md5", payload, payload,
			map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])}, 400)
		if got := posted(); got != before {
			t.Fatalf("rejected bodies posted %d documents", got-before)
		}
		f.signed(t, "HEAD", "/dir/bad-sha", "", "", nil, 404)
		f.signed(t, "GET", "/dir/", "", "", nil, 404)
		sum = md5.Sum([]byte(payload))
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		out := f.signed(t, "PUT", "/dir/good", payload, payload,
			map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])}, 200)
		if out.Header().Get("ETag") != etag || posted() != before+1 {
			t.Fatalf("good PUT: etag %q, posted %d", out.Header().Get("ETag"), posted()-before)
		}
		out = f.signed(t, "GET", "/dir/good", "", "", nil, 200)
		if out.Body.String() != payload || out.Header().Get("ETag") != etag {
			t.Fatalf("streamed object: %d bytes, etag %q", out.Body.Len(), out.Header().Get("ETag"))
		}
	})
}

func TestS3C1Keys(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3Fixture(t, database)
		t.Cleanup(func() { _ = f.stop() })
		const key = "Reklams\u008dz.pdf"
		const escaped = "Reklams%C2%8Dz.pdf"
		const copyPath = "/Junqueira%C3%A2%C2%80%C2%99s.epub"
		const payload = "C1 object data"
		f.signed(t, "PUT", "/"+escaped, payload, payload, nil, 200)
		f.signed(t, "HEAD", "/"+escaped, "", "", nil, 200)
		if got := f.signed(t, "GET", "/"+escaped, "", "", nil, 200).Body.String(); got != payload {
			t.Fatalf("GET body = %q, want %q", got, payload)
		}
		for _, tc := range []struct{ query, key, encoding string }{
			{"?list-type=2", key, ""},
			{"?list-type=2&encoding-type=url", escaped, "url"},
		} {
			out := f.signed(t, "GET", tc.query+"&prefix=Reklams%C2%8D", "", "", nil, 200)
			var listing struct {
				EncodingType string
				Keys         []string `xml:"Contents>Key"`
			}
			if err := xml.Unmarshal(out.Body.Bytes(), &listing); err != nil ||
				listing.EncodingType != tc.encoding || !slices.Equal(listing.Keys, []string{tc.key}) {
				t.Fatalf("ListObjectsV2 %s: got %+v (%v), want key %q with encoding %q", tc.query, listing, err, tc.key, tc.encoding)
			}
		}
		f.signed(t, "PUT", copyPath, "", "", map[string]string{"X-Amz-Copy-Source": "drive/" + escaped}, 200)
		if got := f.signed(t, "GET", copyPath, "", "", nil, 200).Body.String(); got != payload {
			t.Fatalf("copied object body = %q, want %q", got, payload)
		}
		for _, path := range []string{"/" + escaped, copyPath} {
			f.signed(t, "DELETE", path, "", "", nil, 204)
			f.signed(t, "HEAD", path, "", "", nil, 404)
		}
	})
}
