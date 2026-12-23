package webui

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func TestGzip(t *testing.T) {
	script := strings.Repeat("console.log('telegramdrive');\n", 400)
	page := "<!doctype html>" + strings.Repeat("<div id=root></div>", 200)
	h := Handler(api(), fstest.MapFS{
		"index.html":          {Data: []byte(page)},
		"assets/app-1.js":     {Data: []byte(script)},
		"assets/small-1.js":   {Data: []byte("1")},
		"assets/font-1.woff2": {Data: []byte(script)},
	}, "/_auth")
	get := func(method, target string, header ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		for i := 0; i < len(header); i += 2 {
			r.Header.Add(header[i], header[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	for target, want := range map[string]string{"/assets/app-1.js": script, "/files/7": page} {
		// The second request is served from the cache.
		for range 2 {
			rec := get(http.MethodGet, target, "Accept-Encoding", "br, gzip;q=0.8")
			if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("Vary") != "Accept-Encoding" ||
				rec.Header().Get("Accept-Ranges") != "" { // offsets in the compressed bytes cannot be resumed
				t.Fatalf("%s: %d %v", target, rec.Code, rec.Header())
			}
			if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) || rec.Body.Len() >= len(want) {
				t.Errorf("%s: Content-Length %s for %d bytes, plain %d", target, got, rec.Body.Len(), len(want))
			}
			zr, err := gzip.NewReader(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			if plain, err := io.ReadAll(zr); err != nil || string(plain) != want {
				t.Errorf("%s: wrong content (%v)", target, err)
			}
		}
		length := get(http.MethodGet, target, "Accept-Encoding", "gzip").Header().Get("Content-Length")
		if rec := get(http.MethodHead, target, "Accept-Encoding", "gzip"); rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != length {
			t.Errorf("HEAD %s: %d bytes, %v", target, rec.Body.Len(), rec.Header())
		}
	}

	for name, header := range map[string][]string{
		"no Accept-Encoding": nil,
		"refused":            {"Accept-Encoding", "gzip;q=0, *"},
		"refused with a tab": {"Accept-Encoding", "gzip;\tq=0"},
		"other codings":      {"Accept-Encoding", "br, zstd"},
	} {
		rec := get(http.MethodGet, "/assets/app-1.js", header...)
		if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != script || rec.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("%s: %v", name, rec.Header())
		}
	}
	if rec := get(http.MethodGet, "/assets/app-1.js", "Accept-Encoding", "gzip", "Range", "bytes=0-6"); rec.Code != http.StatusPartialContent ||
		rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "console" {
		t.Errorf("range: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
	for _, target := range []string{"/assets/small-1.js", "/assets/font-1.woff2"} {
		if rec := get(http.MethodGet, target, "Accept-Encoding", "gzip"); rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Vary") != "" {
			t.Errorf("%s was compressed: %v", target, rec.Header())
		}
	}
	first := get(http.MethodGet, "/", "Accept-Encoding", "gzip")
	if rec := get(http.MethodGet, "/", "Accept-Encoding", "gzip", "If-Modified-Since", first.Header().Get("Last-Modified")); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Errorf("revalidation: %d with %d bytes", rec.Code, rec.Body.Len())
	}
	// An answer without a body must not announce the length of one.
	if rec := get(http.MethodGet, "/", "Accept-Encoding", "gzip", "If-Match", `"other"`); rec.Code != http.StatusPreconditionFailed ||
		rec.Header().Get("Content-Length") != "" || rec.Header().Get("Content-Encoding") != "" {
		t.Errorf("failed precondition: %d %v", rec.Code, rec.Header())
	}
}
