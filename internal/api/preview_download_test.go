package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func previewAPI(t *testing.T, database *db.DB) (http.Handler, *http.Cookie) {
	t.Helper()
	handler, session := phase1API(t, database, &config.Config{})
	phase1Request(t, handler, session, "POST", "/api/setup/encryption", `{"passphrase":null}`, 200, "")
	phase1Request(t, handler, session, "POST", "/api/admin/accounts", `{"kind":"bot","token":"offline-test-token","label":"Dev"}`, 201, "")
	phase1Request(t, handler, session, "POST", "/api/admin/channels", `{"owner_user_id":"1","telegram_id":100}`, 201, "")
	return handler, session
}

func uploadPreviewFile(t *testing.T, database *db.DB, handler http.Handler, session *http.Cookie, name, storedMIME string, payload []byte) string {
	t.Helper()
	body := fmt.Sprintf(`{"parent_id":"0","name":%q,"size":%d,"mtime":1764670000}`, name, len(payload))
	started := phase1Request(t, handler, session, "POST", "/api/uploads", body, 201, "")
	var upload struct {
		ID string `json:"upload_id"`
	}
	if err := json.Unmarshal(started.Body.Bytes(), &upload); err != nil || upload.ID == "" {
		t.Fatalf("missing upload ID: %s (%v)", started.Body, err)
	}
	finished := phase1Request(t, handler, session, "PUT", "/api/uploads/"+upload.ID+"/parts/1?offset=0", string(payload), 200, "")
	var result struct {
		Node node `json:"node"`
	}
	if err := json.Unmarshal(finished.Body.Bytes(), &result); err != nil || result.Node.ID == "" {
		t.Fatalf("missing file node: %s (%v)", finished.Body, err)
	}
	if storedMIME != "" {
		// Model metadata from S3, WebDAV, or older uploads.
		phase1SQL(t, database, "UPDATE nodes SET mime = ? WHERE id = ?", storedMIME, nodeID(result.Node))
	}
	return "/api/nodes/" + result.Node.ID + "/content"
}

func TestDownloadInlineMedia(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, session := previewAPI(t, database)
		for _, tc := range []struct {
			name, storedMIME, query, disposition, contentType string
		}{
			{"default.mp4", "video/mp4", "", "attachment", "video/mp4"},
			{"movie.MP4", "", "?inline=1", "inline", "video/mp4"},
			{"été.jpg", "application/octet-stream", "?inline=1", "inline", "image/jpeg"},
			{"image.webp", "application/octet-stream; name=unknown", "?inline=1", "inline", "image/webp"},
			{"audio.m4a", "", "?inline=1", "inline", "audio/mp4"},
			{"track.vtt", "", "?inline=1", "inline", "text/vtt; charset=utf-8"},
			{"track.srt", "", "?inline=1", "attachment", "text/plain; charset=utf-8"},
			{"icon.ico", "", "?inline=1", "attachment", "image/x-icon"},
			{"markup.html", "text/html; charset=utf-8", "?inline=1", "attachment", "text/html"},
			{"vector.svg", "", "?inline=1", "attachment", "image/svg+xml"},
			{"script.js", "application/javascript", "?inline=1", "attachment", "application/javascript"},
			{"mislabeled.jpg", "text/xml", "?inline=1", "attachment", "text/xml"},
			{"opaque.bin", "", "?inline=1", "attachment", "application/octet-stream"},
			{"opt-out.webm", "", "?inline=true", "attachment", "video/webm"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				target := uploadPreviewFile(t, database, handler, session, tc.name, tc.storedMIME, []byte("preview payload"))
				out := phase1Request(t, handler, session, "GET", target+tc.query, "", 200, "")
				got, params, err := mime.ParseMediaType(out.Header().Get("Content-Disposition"))
				if err != nil || got != tc.disposition || params["filename"] != tc.name {
					t.Errorf("Content-Disposition = %q, want %s with filename %q", out.Header().Get("Content-Disposition"), tc.disposition, tc.name)
				}
				for header, want := range map[string]string{
					"Content-Type":            tc.contentType,
					"Content-Security-Policy": "sandbox",
					"X-Content-Type-Options":  "nosniff",
				} {
					if got := out.Header().Get(header); got != want {
						t.Errorf("%s = %q, want %q", header, got, want)
					}
				}
				if out.Body.String() != "preview payload" {
					t.Errorf("unexpected payload: %q", out.Body)
				}
			})
		}
	})
}

func TestDownloadMediaRangeAndRevalidation(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, session := previewAPI(t, database)
		payload := make([]byte, 3*tg.MaxReadLimit+17)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		target := uploadPreviewFile(t, database, handler, session, "video.mp4", "", payload) + "?inline=1"
		request := func(t *testing.T, method string, headers map[string]string, want int) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, target, nil)
			req.AddCookie(session)
			for key, value := range headers {
				req.Header.Set(key, value)
			}
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if out.Code != want {
				t.Fatalf("%s %v returned %d, want %d", method, headers, out.Code, want)
			}
			return out
		}

		head := request(t, "HEAD", nil, http.StatusOK)
		etag := head.Header().Get("ETag")
		if len(etag) < 3 || etag[0] != '"' || etag[len(etag)-1] != '"' {
			t.Errorf("HEAD ETag = %q, want a strong ETag", etag)
		}
		if head.Body.Len() != 0 || head.Header().Get("Content-Length") != fmt.Sprint(len(payload)) {
			t.Errorf("HEAD returned %d body bytes and Content-Length %q", head.Body.Len(), head.Header().Get("Content-Length"))
		}

		for _, start := range []int{0, tg.MaxReadLimit + 19} {
			t.Run(fmt.Sprint(start), func(t *testing.T) {
				headers := map[string]string{"Range": fmt.Sprintf("bytes=%d-", start)}
				if start > 0 {
					headers["If-Range"] = etag
				}
				out := request(t, "GET", headers, http.StatusPartialContent)
				if !bytes.Equal(out.Body.Bytes(), payload[start:]) {
					t.Errorf("received %d bytes, want the exact %d bytes at offset %d", out.Body.Len(), len(payload)-start, start)
				}
				for header, want := range map[string]string{
					"Content-Range":     fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)),
					"ETag":              etag,
					"X-Accel-Buffering": "no",
					"Cache-Control":     "private, no-cache",
					"Vary":              "Cookie",
				} {
					if got := out.Header().Get(header); got != want {
						t.Errorf("%s = %q, want %q", header, got, want)
					}
				}
			})
		}
		cached := request(t, "GET", map[string]string{"If-None-Match": etag}, http.StatusNotModified)
		if cached.Body.Len() != 0 || cached.Header().Get("ETag") != etag {
			t.Errorf("304 returned %d body bytes and ETag %q", cached.Body.Len(), cached.Header().Get("ETag"))
		}
		full := request(t, "GET", map[string]string{"Range": "bytes=2-5", "If-Range": `"old"`}, http.StatusOK)
		if !bytes.Equal(full.Body.Bytes(), payload) || full.Header().Get("Content-Range") != "" {
			t.Errorf("stale If-Range returned %d body bytes and Content-Range %q", full.Body.Len(), full.Header().Get("Content-Range"))
		}
		badRange := request(t, "GET", map[string]string{"Range": fmt.Sprintf("bytes=%d-", len(payload))}, http.StatusRequestedRangeNotSatisfiable)
		if got, want := badRange.Header().Get("Content-Range"), fmt.Sprintf("bytes */%d", len(payload)); got != want {
			t.Errorf("416 Content-Range = %q, want %q", got, want)
		}
	})
}

type concurrentPreviewStorage struct {
	tg.Storage
	first  int64
	second int64
	ready  chan struct{}
}

func (s concurrentPreviewStorage) ReadRange(ctx context.Context, account tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	switch offset {
	case s.first:
		select {
		case <-s.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case s.second:
		close(s.ready)
	}
	return s.Storage.ReadRange(ctx, account, ref, offset, limit)
}

func TestDownloadMediaRangePrefetchesWindows(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		payload := bytes.Repeat([]byte{7}, 4*tg.MaxReadLimit)
		u := correctnessUpload(t, s, "seek.mp4", int64(len(payload)))
		part := correctnessPart(t, s, u)
		if err := s.storeChunk(t.Context(), u, &part, 1, "owner", 0, u.Size, bytes.NewReader(payload), func() {}); err != nil {
			t.Fatal(err)
		}
		n, err := s.finishUpload(t.Context(), u)
		if err != nil {
			t.Fatal(err)
		}
		correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.download-prefetch','2',?)", time.Now().UTC())

		start := tg.MaxReadLimit + 19
		for _, end := range []int{0, len(payload) - 2} {
			t.Run(fmt.Sprint(end), func(t *testing.T) {
				// Serving the range requires fetching both windows concurrently.
				s.storage = concurrentPreviewStorage{
					Storage: storage, first: 2 * tg.MaxReadLimit, second: 3 * tg.MaxReadLimit, ready: make(chan struct{}),
				}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/nodes/"+n.ID+"/content", nil)
				req.SetPathValue("id", n.ID)
				rangeHeader, limit := fmt.Sprintf("bytes=%d-", start), len(payload)
				if end != 0 {
					rangeHeader, limit = fmt.Sprintf("bytes=%d-%d", start, end), end+1
				}
				req.Header.Set("Range", rangeHeader)
				out := httptest.NewRecorder()
				s.content(out, req, user{ID: "1"}, "")
				if out.Code != http.StatusPartialContent || !bytes.Equal(out.Body.Bytes(), payload[start:limit]) {
					t.Errorf("GET %s returned %d and %d bytes, want 206 and %d bytes", rangeHeader, out.Code, out.Body.Len(), limit-start)
				}
			})
		}
	})
}
