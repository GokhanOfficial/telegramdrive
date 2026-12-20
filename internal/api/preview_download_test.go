package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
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
			{"audio.aac", "", "?inline=1", "inline", "audio/aac"},
			{"manual.PDF", "application/octet-stream", "?inline=1", "inline", "application/pdf"},
			{"default.pdf", "", "", "attachment", "application/pdf"},
			{"notes.txt", "", "?inline=1", "inline", "text/plain; charset=utf-8"},
			{"README.md", "", "?inline=1", "inline", "text/markdown; charset=utf-8"},
			{"data.json", "", "?inline=1", "inline", "application/json; charset=utf-8"},
			{"data.csv", "", "?inline=1", "inline", "text/csv; charset=utf-8"},
			{"data.tsv", "", "?inline=1", "inline", "text/tab-separated-values; charset=utf-8"},
			{"source.go", "", "?inline=1", "inline", "text/plain; charset=utf-8"},
			{"track.vtt", "", "?inline=1", "inline", "text/vtt; charset=utf-8"},
			{"track.srt", "", "?inline=1", "attachment", "text/plain; charset=utf-8"},
			{"icon.ico", "", "?inline=1", "attachment", "image/x-icon"},
			{"markup.html", "text/html; charset=utf-8", "?inline=1", "attachment", "text/html"},
			{"markup.HTM", "text/plain", "?inline=1", "attachment", "text/plain"},
			{"vector.svg", "", "?inline=1", "attachment", "image/svg+xml"},
			{"mislabeled.SVG", "text/plain", "?inline=1", "attachment", "text/plain"},
			{"script.js", "application/javascript", "?inline=1", "attachment", "application/javascript"},
			{"fallback.JS", "", "?inline=1", "attachment", "text/plain; charset=utf-8"},
			{"script.txt", "text/javascript", "?inline=1", "attachment", "text/javascript"},
			{"markup.xml", "application/xml", "?inline=1", "attachment", "application/xml"},
			{"mislabeled.xml", "text/plain", "?inline=1", "attachment", "text/plain"},
			{"markup.xhtml", "application/xhtml+xml", "?inline=1", "attachment", "application/xhtml+xml"},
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
					"Cache-Control":           "private, no-cache",
					"Vary":                    "Cookie",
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

func TestDownloadC1Filename(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		handler, session := previewAPI(t, database)
		const folder = "Archive\u0084"
		const originalName = "Reklams\u008dz.pdf"
		const name = "Junqueiraâ\u0080\u0099s.epub"
		const payload = "C1 download payload"
		contentURL := uploadPreviewFile(t, database, handler, session, originalName, "", []byte(payload))
		nodeURL := strings.TrimSuffix(contentURL, "/content")
		id := strings.TrimPrefix(nodeURL, "/api/nodes/")

		created := phase1Request(t, handler, session, "POST", "/api/nodes",
			fmt.Sprintf(`{"parent_id":"0","name":%q}`, folder), 201, "")
		var dir node
		if err := json.Unmarshal(created.Body.Bytes(), &dir); err != nil || dir.Name != folder || dir.ID == "" {
			t.Fatalf("created directory = %+v (%v), want name %q", dir, err, folder)
		}
		phase1Request(t, handler, session, "PATCH", nodeURL, fmt.Sprintf(`{"name":%q}`, name), 200, "")
		moved := phase1Request(t, handler, session, "POST", "/api/nodes/move",
			fmt.Sprintf(`{"ids":[%q],"target_id":%q}`, id, dir.ID), 200, "")
		var result struct{ Nodes []node }
		if err := json.Unmarshal(moved.Body.Bytes(), &result); err != nil || len(result.Nodes) != 1 ||
			result.Nodes[0].ID != id || result.Nodes[0].Name != name || result.Nodes[0].Parent == nil ||
			*result.Nodes[0].Parent != dir.ID {
			t.Fatalf("move response = %q (%v), want file %q under %q", moved.Body, err, name, dir.ID)
		}

		out := phase1Request(t, handler, session, "GET", contentURL, "", 200, "")
		disposition := out.Header().Get("Content-Disposition")
		const want = "attachment; filename*=utf-8''Junqueira%C3%A2%C2%80%C2%99s.epub"
		_, params, err := mime.ParseMediaType(disposition)
		if err != nil || disposition != want || params["filename"] != name {
			t.Fatalf("Content-Disposition = %q (%v), want %q", disposition, err, want)
		}
		if got := out.Body.String(); got != payload {
			t.Fatalf("download body = %q, want %q", got, payload)
		}
	})
}

type headPreviewStorage struct {
	tg.Storage
	t *testing.T
}

func (s headPreviewStorage) ReadRange(ctx context.Context, account tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	s.t.Error("HEAD attempted to read Telegram file bytes")
	return s.Storage.ReadRange(ctx, account, ref, offset, limit)
}

func TestDownloadPreviewHeadAndBoundedRange(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		payload := make([]byte, (2<<20)+17)
		for i := range payload {
			payload[i] = byte(i % 251)
		}
		for _, tc := range []struct {
			name, contentType string
			length            int
		}{
			{"manual.pdf", "application/pdf", 256 << 10},
			{"notes.txt", "text/plain; charset=utf-8", 2 << 20},
		} {
			t.Run(tc.name, func(t *testing.T) {
				u := correctnessUpload(t, s, tc.name, int64(len(payload)))
				part := correctnessPart(t, s, u)
				if err := s.storeChunk(t.Context(), u, &part, 1, "owner", 0, u.Size, bytes.NewReader(payload), func() {}); err != nil {
					t.Fatal(err)
				}
				n, err := s.finishUpload(t.Context(), u)
				if err != nil {
					t.Fatal(err)
				}
				request := func(method, byteRange string) *httptest.ResponseRecorder {
					req := httptest.NewRequestWithContext(t.Context(), method, "/api/nodes/"+n.ID+"/content?inline=1", nil)
					req.SetPathValue("id", n.ID)
					if byteRange != "" {
						req.Header.Set("Range", byteRange)
					}
					out := httptest.NewRecorder()
					s.content(out, req, user{ID: "1"}, "")
					return out
				}

				s.storage = headPreviewStorage{Storage: storage, t: t}
				head := request(http.MethodHead, "")
				s.storage = storage
				if head.Code != http.StatusOK || head.Body.Len() != 0 {
					t.Errorf("HEAD returned %d and %d body bytes, want 200 and an empty body", head.Code, head.Body.Len())
				}
				etag := head.Header().Get("ETag")
				if len(etag) < 3 || etag[0] != '"' || etag[len(etag)-1] != '"' {
					t.Errorf("HEAD ETag = %q, want a strong ETag", etag)
				}
				for header, want := range map[string]string{
					"Accept-Ranges":  "bytes",
					"Content-Length": fmt.Sprint(len(payload)),
					"Content-Type":   tc.contentType,
				} {
					if got := head.Header().Get(header); got != want {
						t.Errorf("HEAD %s = %q, want %q", header, got, want)
					}
				}

				out := request(http.MethodGet, fmt.Sprintf("bytes=0-%d", tc.length-1))
				if out.Code != http.StatusPartialContent || !bytes.Equal(out.Body.Bytes(), payload[:tc.length]) {
					t.Errorf("bounded GET returned %d and %d body bytes, want 206 and the first %d bytes", out.Code, out.Body.Len(), tc.length)
				}
				for header, want := range map[string]string{
					"Content-Range":  fmt.Sprintf("bytes 0-%d/%d", tc.length-1, len(payload)),
					"Content-Length": fmt.Sprint(tc.length),
					"Content-Type":   tc.contentType,
					"ETag":           etag,
				} {
					if got := out.Header().Get(header); got != want {
						t.Errorf("GET %s = %q, want %q", header, got, want)
					}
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
		d := protocolDrive{s: s, owner: 1}
		for _, protocol := range []string{"http", "dav", "s3"} {
			for _, end := range []int{0, len(payload) - 2} {
				t.Run(fmt.Sprint(protocol, end), func(t *testing.T) {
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
					switch protocol {
					case "dav":
						d.davContent(out, req, []string{n.Name})
					case "s3":
						if err := d.s3Content(out, req, s3Path{names: []string{n.Name}}); err != nil {
							t.Fatal(err)
						}
					default:
						s.content(out, req, user{ID: "1"}, "")
					}
					if out.Code != http.StatusPartialContent || !bytes.Equal(out.Body.Bytes(), payload[start:limit]) {
						t.Errorf("GET %s returned %d and %d bytes, want 206 and %d bytes", rangeHeader, out.Code, out.Body.Len(), limit-start)
					}
				})
			}
		}
		for _, mode := range []string{"zip", "compress"} {
			t.Run(mode, func(t *testing.T) {
				s.storage = concurrentPreviewStorage{Storage: storage, first: tg.MaxReadLimit, second: 2 * tg.MaxReadLimit, ready: make(chan struct{})}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				output := zip.NewWriter(io.Discard)
				if mode == "zip" {
					if err := s.zipFile(ctx, 1, zipItem{ID: nodeID(*n), Name: n.Name}, output); err != nil {
						t.Fatal(err)
					}
				} else {
					meter := &archiveStorage{Storage: s.storage}
					if err := d.addArchiveFile(ctx, output, archiveItem{n: *n, name: n.Name}, meter); err != nil {
						t.Fatal(err)
					}
					if got := meter.bytes.Load(); got != int64(len(payload)) {
						t.Fatalf("archive storage meter=%d", got)
					}
				}
				if err := output.Close(); err != nil {
					t.Fatal(err)
				}
			})
		}
		correctnessSQL(t, s, "UPDATE accounts SET enabled=FALSE")
		head := httptest.NewRequest("HEAD", "/", nil)
		head.Header.Set("Range", "bytes=1-9")
		out := httptest.NewRecorder()
		d.davContent(out, head, []string{n.Name})
		if out.Code != 206 || out.Header().Get("Content-Length") != "9" || out.Body.Len() != 0 {
			t.Errorf("HEAD with unavailable storage: %d %v", out.Code, out.Header())
		}
	})
}

type canceledWindowStorage struct {
	tg.Storage
	started chan context.Context
}

func (s canceledWindowStorage) ReadRange(ctx context.Context, _ tg.AccountID, _ tg.MessageRef, _ int64, _ int) ([]byte, error) {
	s.started <- ctx
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDownloadSeekAndCloseCancelPrefetch(t *testing.T) {
	d, _ := performanceDrive(t)
	d.s.config = &config.Config{}
	started := make(chan context.Context, 4)
	const size = 2 * tg.MaxReadLimit
	r := &downloadReader{ctx: t.Context(), storage: canceledWindowStorage{started: started}, size: size, parts: []downloadPart{{stored: size, size: size, readers: []tg.AccountID{1}}}}
	if err := d.s.enablePrefetch(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		r.prefetchWindows(0, 0)
		var ctx context.Context
		select {
		case ctx = <-started:
		case <-time.After(time.Second):
			t.Fatal("prefetch did not start")
		}
		if i == 0 {
			r.Seek(size, io.SeekStart)
		} else {
			r.Close()
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("prefetch was not canceled")
		}
	}
}
