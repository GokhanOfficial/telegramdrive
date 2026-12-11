package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

type bandwidthResponse struct {
	Username   string `json:"username"`
	Uploaded   *int64 `json:"uploaded_bytes"`
	Downloaded *int64 `json:"downloaded_bytes"`
}

func (b bandwidthResponse) check(t *testing.T, uploaded, downloaded int64) {
	t.Helper()
	if b.Uploaded == nil || b.Downloaded == nil {
		t.Fatalf("%s: bandwidth fields are missing", b.Username)
	}
	if *b.Uploaded != uploaded || *b.Downloaded != downloaded {
		t.Fatalf("%s: uploaded=%d downloaded=%d, want %d and %d",
			b.Username, *b.Uploaded, *b.Downloaded, uploaded, downloaded)
	}
}

func meBandwidth(t *testing.T, handler http.Handler, cookie *http.Cookie) bandwidthResponse {
	t.Helper()
	out := phase1Request(t, handler, cookie, "GET", "/api/auth/me", "", 200, "")
	var response struct{ User bandwidthResponse }
	if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.User
}

// A response writer that accepts exactly one partial write and then disconnects.
type disconnectedWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w disconnectedWriter) Write(p []byte) (int, error) {
	n, _ := w.ResponseRecorder.Write(p[:min(3, len(p))])
	w.cancel()
	return n, io.ErrClosedPipe
}

func TestWebBandwidth(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, admin := previewAPI(t, database)
		target := uploadPreviewFile(t, database, handler, admin, "movie.mp4", "", []byte("0123456789"))
		meBandwidth(t, handler, admin).check(t, 10, 0)

		started := phase1Request(t, handler, admin, "POST", "/api/uploads",
			`{"parent_id":"0","name":"partial.bin","size":10,"mtime":1764670000}`, 201, "")
		var upload struct {
			ID string `json:"upload_id"`
		}
		if err := json.Unmarshal(started.Body.Bytes(), &upload); err != nil || upload.ID == "" {
			t.Fatalf("upload initiation: %s (%v)", started.Body, err)
		}
		short := httptest.NewRequest("PUT", "/api/uploads/"+upload.ID+"/parts/1?offset=0", strings.NewReader("abc"))
		short.ContentLength = 10
		short.AddCookie(admin)
		short.Header.Set("X-TGD-CSRF", "1")
		s3Expect(t, handler, short, 400)
		meBandwidth(t, handler, admin).check(t, 13, 0)

		get := func(method, url, key, value string, want int) *httptest.ResponseRecorder {
			t.Helper()
			r := httptest.NewRequest(method, url, nil)
			r.AddCookie(admin)
			if key != "" {
				r.Header.Set(key, value)
			}
			return s3Expect(t, handler, r, want)
		}
		full := get("GET", target, "", "", 200)
		if got := get("GET", target+"?inline=1", "Range", "bytes=2-5", 206).Body.String(); got != "2345" {
			t.Fatalf("range body = %q", got)
		}
		get("HEAD", target, "Range", "bytes=0-4", 206)
		get("GET", target, "If-None-Match", full.Header().Get("ETag"), 304)
		get("GET", target, "Range", "bytes=100-102", 416)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := httptest.NewRequestWithContext(ctx, "GET", target, nil)
		r.AddCookie(admin)
		broken := disconnectedWriter{httptest.NewRecorder(), cancel}
		handler.ServeHTTP(broken, r)
		if got := broken.Body.String(); got != "012" {
			t.Fatalf("partial body = %q", got)
		}
		meBandwidth(t, handler, admin).check(t, 13, 17)

		id := strings.TrimSuffix(strings.TrimPrefix(target, "/api/nodes/"), "/content")
		zipURL := "/api/zip?ids=" + id
		archive := get("GET", zipURL, "", "", 200).Body
		reader, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
		if err != nil || len(reader.File) != 1 || reader.File[0].Name != "movie.mp4" {
			t.Fatalf("ZIP response is missing movie.mp4: %v", err)
		}
		get("HEAD", zipURL, "", "", 200)

		// Defer must persist bytes written before zipNodes aborts the HTTP stream.
		func() {
			defer func() {
				if recovered := recover(); recovered != http.ErrAbortHandler {
					t.Fatalf("ZIP disconnect panic = %v", recovered)
				}
			}()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := httptest.NewRequestWithContext(ctx, "GET", zipURL, nil)
			r.AddCookie(admin)
			handler.ServeHTTP(disconnectedWriter{httptest.NewRecorder(), cancel}, r)
		}()
		wantDownloaded := 20 + int64(archive.Len())
		meBandwidth(t, handler, admin).check(t, 13, wantDownloaded)

		const parallelDownloads = 8
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, parallelDownloads)
		for range parallelDownloads {
			go func() {
				r := httptest.NewRequest("GET", target, nil)
				r.AddCookie(admin)
				r.Header.Set("Range", "bytes=0-1")
				w := httptest.NewRecorder()
				<-start
				handler.ServeHTTP(w, r)
				results <- w
			}()
		}
		close(start)
		for range parallelDownloads {
			w := <-results
			if w.Code != 206 || w.Body.String() != "01" {
				t.Errorf("concurrent range returned %d %q", w.Code, w.Body.String())
			}
		}
		wantDownloaded += 2 * parallelDownloads
		meBandwidth(t, handler, admin).check(t, 13, wantDownloaded)

		phase1Request(t, handler, admin, "POST", "/api/admin/users",
			`{"username":"other","password":"other-test-password","role":"user"}`, 201, "")
		other := phase1Request(t, handler, nil, "POST", "/api/auth/login",
			`{"username":"other","password":"other-test-password"}`, 200, "").Result().Cookies()[0]
		meBandwidth(t, handler, other).check(t, 0, 0)
		phase1Request(t, handler, other, "GET", "/api/admin/users", "", 403, "")
		out := phase1Request(t, handler, admin, "GET", "/api/admin/users", "", 200, "")
		var listing struct{ Users []bandwidthResponse }
		if err := json.Unmarshal(out.Body.Bytes(), &listing); err != nil || len(listing.Users) != 2 {
			t.Fatalf("admin listing: %s (%v)", out.Body, err)
		}
		listing.Users[0].check(t, 13, wantDownloaded)
		listing.Users[1].check(t, 0, 0)
		out = phase1Request(t, handler, admin, "PATCH", "/api/admin/users/1", `{"quota_bytes":100000}`, 200, "")
		var updated bandwidthResponse
		if err := json.Unmarshal(out.Body.Bytes(), &updated); err != nil {
			t.Fatal(err)
		}
		updated.check(t, 13, wantDownloaded)
	})
}

func TestProtocolBandwidth(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3Fixture(t, database)
		t.Cleanup(func() { _ = f.stop() })
		admin := phase1Request(t, f.handler, nil, "POST", "/api/auth/login",
			`{"username":"owner","password":"long-test-password"}`, 200, "").Result().Cookies()[0]
		out := phase1Request(t, f.handler, admin, "POST", "/api/auth/app-passwords",
			`{"label":"bandwidth-test","password":"long-test-password"}`, 201, "")
		var credential struct{ Password string }
		if err := json.Unmarshal(out.Body.Bytes(), &credential); err != nil || credential.Password == "" {
			t.Fatalf("invalid app-password response: %v", err)
		}
		dav := func(method string, body io.Reader, length int64, headers map[string]string, status int) *httptest.ResponseRecorder {
			t.Helper()
			r := httptest.NewRequest(method, "/webdav/transfer.txt", body)
			r.ContentLength = length
			r.SetBasicAuth("owner", credential.Password)
			for k, v := range headers {
				r.Header.Set(k, v)
			}
			return s3Expect(t, f.handler, r, status)
		}
		dav("PUT", strings.NewReader("known"), 5, nil, 201)
		dav("PUT", strings.NewReader("spooled"), -1, nil, 204)
		get := dav("GET", nil, 0, nil, 200)
		if get.Body.String() != "spooled" {
			t.Fatalf("DAV body = %q", get.Body.String())
		}
		dav("HEAD", nil, 0, nil, 200)
		dav("GET", nil, 0, map[string]string{"If-None-Match": get.Header().Get("ETag")}, 304)
		dav("PROPFIND", strings.NewReader(""), 0, map[string]string{"Depth": "0"}, 207)
		meBandwidth(t, f.handler, admin).check(t, 12, 7)

		const key = "/object"
		f.signed(t, "PUT", key, "object", "object", nil, 200)
		// The body is transferred even when its digest fails verification.
		f.signed(t, "PUT", key, "bad", "different", nil, 400)
		get = f.signed(t, "GET", key, "", "", map[string]string{"Range": "bytes=1-3"}, 206)
		if get.Body.String() != "bje" {
			t.Fatalf("S3 range = %q", get.Body.String())
		}
		f.signed(t, "HEAD", key, "", "", nil, 200)
		f.signed(t, "GET", key, "", "", map[string]string{"If-None-Match": get.Header().Get("ETag")}, 304)
		f.signed(t, "GET", "?list-type=2", "", "", nil, 200)
		f.signed(t, "PUT", "/copy", "", "", map[string]string{"X-Amz-Copy-Source": "drive" + key}, 200)
		meBandwidth(t, f.handler, admin).check(t, 21, 10)

		out = f.signed(t, "POST", key+"?uploads=", "", "", nil, 200)
		var init struct{ UploadId string }
		if err := xml.Unmarshal(out.Body.Bytes(), &init); err != nil || init.UploadId == "" {
			t.Fatalf("multipart initiation: %s (%v)", out.Body, err)
		}
		upload := key + "?uploadId=" + init.UploadId
		f.signed(t, "PUT", upload+"&partNumber=1", "old", "old", nil, 200)
		tag := f.signed(t, "PUT", upload+"&partNumber=1", "final", "final", nil, 200).Header().Get("ETag")
		meBandwidth(t, f.handler, admin).check(t, 29, 10)
		complete := fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", tag)
		f.signed(t, "POST", upload, complete, complete, nil, 200)
		if got := f.signed(t, "GET", key, "", "", nil, 200).Body.String(); got != "final" {
			t.Fatalf("completed object = %q", got)
		}
		meBandwidth(t, f.handler, admin).check(t, 29, 15)

		if err := f.stop(); err != nil {
			t.Fatal(err)
		}
		restarted, stop := New(database, f.cfg, nil)
		t.Cleanup(func() { _ = stop() })
		meBandwidth(t, restarted, admin).check(t, 29, 15)
	})
}
