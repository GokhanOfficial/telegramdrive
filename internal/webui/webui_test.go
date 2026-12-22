package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func app() fstest.MapFS {
	return fstest.MapFS{
		"index.html":            {Data: []byte("<!doctype html><div id=root></div>")},
		"README.md":             {Data: []byte("readme")},
		"favicon.svg":           {Data: []byte("<svg/>")},
		"theme-init.js":         {Data: []byte("1")},
		"assets/index-abc.js":   {Data: []byte("console.log(1)")},
		"assets/index-abc.css":  {Data: []byte("body{}")},
		"assets/plex-400.woff2": {Data: []byte("wOF2")},
		"assets/hash.worker.js": {Data: []byte("self.onmessage=1")},
	}
}

// api records that it was reached and answers like the real API.
func api() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-From", "api")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusTeapot)
	})
}

func do(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestReservedPathsReachTheAPI(t *testing.T) {
	h := Handler(api(), app(), "/_auth")
	for _, target := range []string{
		"/api", "/api/", "/api/auth/me", "/api/nodes/0/children?limit=1",
		"/healthz", "/webdav", "/webdav/", "/webdav/a/b.txt",
		"/s3", "/s3/", "/s3/drive/file.bin", "/s3/drive?list-type=2",
		"/_auth/self-service/login/browser", "/_auth/",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead, "PROPFIND", http.MethodPut} {
			if rec := do(h, method, target); rec.Header().Get("X-From") != "api" {
				t.Errorf("%s %s served by the UI (status %d)", method, target, rec.Code)
			}
		}
	}
}

func TestNonGetMethodsReachTheAPI(t *testing.T) {
	h := Handler(api(), app(), "/_auth")
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		if rec := do(h, method, "/files/12"); rec.Header().Get("X-From") != "api" {
			t.Errorf("%s /files/12 served by the UI", method)
		}
	}
}

func TestLookalikePathsAreNotReserved(t *testing.T) {
	for _, p := range []string{"/apis", "/api-docs", "/s3x", "/webdavx", "/healthzz", "/files/api"} {
		if IsReserved(p) {
			t.Errorf("IsReserved(%q) = true", p)
		}
	}
}

func TestClientRoutesFallBackToIndex(t *testing.T) {
	h := Handler(api(), app(), "/_auth")
	for _, target := range []string{"/", "/files", "/files/42", "/search?q=x", "/settings/security", "/invite/AbC_-9", "/index.html"} {
		rec := do(h, http.MethodGet, target)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "id=root") {
			t.Fatalf("GET %s: %d %q", target, rec.Code, rec.Body.String())
		}
		hdr := rec.Header()
		if hdr.Get("Cache-Control") != "no-cache" || hdr.Get("Content-Type") != "text/html; charset=utf-8" {
			t.Errorf("GET %s headers: %v", target, hdr)
		}
		csp := hdr.Get("Content-Security-Policy")
		for _, want := range []string{"script-src 'self' 'wasm-unsafe-eval'", "frame-ancestors 'none'", "worker-src 'self' blob:", "media-src 'self' blob:"} {
			if !strings.Contains(csp, want) {
				t.Errorf("GET %s: CSP %q lacks %q", target, csp, want)
			}
		}
		if hdr.Get("X-Content-Type-Options") != "nosniff" || hdr.Get("X-Frame-Options") != "DENY" {
			t.Errorf("GET %s: missing hardening headers: %v", target, hdr)
		}
	}
}

func TestAssetsAreLongCachedWithCorrectTypes(t *testing.T) {
	h := Handler(api(), app(), "/_auth")
	cases := map[string]string{
		"/assets/index-abc.js":   "text/javascript; charset=utf-8",
		"/assets/hash.worker.js": "text/javascript; charset=utf-8",
		"/assets/index-abc.css":  "text/css; charset=utf-8",
		"/assets/plex-400.woff2": "font/woff2",
	}
	for target, ct := range cases {
		rec := do(h, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", target, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != ct {
			t.Errorf("GET %s: Content-Type %q, want %q", target, got, ct)
		}
		if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("GET %s: Cache-Control %q", target, got)
		}
	}
	// Unhashed root files must revalidate.
	for _, target := range []string{"/favicon.svg", "/theme-init.js"} {
		rec := do(h, http.MethodGet, target)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("GET %s: %d %q", target, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}
	if ct := do(h, http.MethodGet, "/favicon.svg").Header().Get("Content-Type"); ct != "image/svg+xml" {
		t.Errorf("favicon Content-Type %q", ct)
	}
}

func TestMissingAssetsAre404NotHTML(t *testing.T) {
	h := Handler(api(), app(), "/_auth")
	for _, target := range []string{"/assets/index-old.js", "/assets/", "/robots.txt", "/README.md"} {
		rec := do(h, http.MethodGet, target)
		if target == "/README.md" {
			// The tracked placeholder is never served as a file.
			if strings.Contains(rec.Body.String(), "readme") {
				t.Errorf("README.md was served")
			}
			continue
		}
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "id=root") {
			t.Errorf("GET %s: %d %q", target, rec.Code, rec.Body.String())
		}
	}
}

func TestTraversalStaysInsideAssets(t *testing.T) {
	h := Handler(api(), app(), "/_auth")
	rec := do(h, http.MethodGet, "/assets/../../etc/passwd")
	if rec.Code == http.StatusOK && !strings.Contains(rec.Body.String(), "id=root") {
		t.Fatalf("traversal served %q", rec.Body.String())
	}
}

func TestHeadServesHeadersOnly(t *testing.T) {
	h := Handler(api(), app(), "/_auth")
	rec := do(h, http.MethodHead, "/files/1")
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD: %d body %d bytes", rec.Code, rec.Body.Len())
	}
}

func TestNotBuiltPage(t *testing.T) {
	h := Handler(api(), fstest.MapFS{"README.md": {Data: []byte("placeholder")}}, "/_auth")
	rec := do(h, http.MethodGet, "/files/1")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Web UI not built") {
		t.Fatalf("not-built page: %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("not-built page is cacheable: %q", rec.Header().Get("Cache-Control"))
	}
	if rec := do(h, http.MethodGet, "/api/auth/me"); rec.Header().Get("X-From") != "api" {
		t.Errorf("API unavailable without a built UI")
	}
}

func TestContentSecurityPolicyAllowsOnlyTheConfiguredKratos(t *testing.T) {
	for kratosURL, want := range map[string]string{
		"/_auth":                     "connect-src 'self';",
		"https://id.example.com":     "connect-src 'self' https://id.example.com;",
		"https://id.example.com/sso": "connect-src 'self' https://id.example.com;",
	} {
		csp := do(Handler(api(), app(), kratosURL), http.MethodGet, "/login").Header().Get("Content-Security-Policy") + ";"
		if !strings.Contains(csp, want) {
			t.Errorf("%s: CSP %q lacks %q", kratosURL, csp, want)
		}
	}
	// A central Kratos leaves /_auth to the client-side router.
	if rec := do(Handler(api(), app(), "https://id.example.com"), http.MethodGet, "/_auth/x"); rec.Header().Get("X-From") == "api" {
		t.Error("/_auth reached the API although Kratos is central")
	}
}
