// Package webui serves the embedded single-page application next to the
// API without shadowing any API, WebDAV, S3 or health route.
package webui

import (
	"bytes"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// reserved lists path roots that always belong to the wrapped handler. A
// root matches itself and everything below it ("/s3" and "/s3/...").
var reserved = []string{"/api", "/healthz", "/webdav", "/s3"}

// contentSecurityPolicy allows only same-origin code. 'wasm-unsafe-eval'
// lets the hashing worker compile BLAKE3 WebAssembly; inline styles are
// used by positioned popovers and virtualized lists.
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; " +
	"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self'; " +
	"media-src 'self' blob:; connect-src 'self'; worker-src 'self' blob:; object-src 'none'; base-uri 'self'; " +
	"form-action 'self'; frame-ancestors 'none'"

// types covers extensions Go's built-in table lacks; distroless images have
// no /etc/mime.types to fill the gaps.
var types = map[string]string{
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".html":        "text/html; charset=utf-8",
	".svg":         "image/svg+xml",
	".json":        "application/json",
	".webmanifest": "application/manifest+json",
	".wasm":        "application/wasm",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".png":         "image/png",
	".ico":         "image/x-icon",
	".txt":         "text/plain; charset=utf-8",
	".map":         "application/json",
}

// IsReserved reports whether an escaped request path belongs to the API.
func IsReserved(escapedPath string) bool {
	for _, root := range reserved {
		if escapedPath == root || strings.HasPrefix(escapedPath, root+"/") {
			return true
		}
	}
	return false
}

// Handler serves GET and HEAD requests for non-reserved paths from assets
// (files as-is, anything else as index.html for client-side routing) and
// passes every other request to next unchanged. kratosURL is where the browser
// reaches Kratos: a path that next serves, or another origin the page may
// connect to.
func Handler(next http.Handler, assets fs.FS, kratosURL string) http.Handler {
	policy := contentSecurityPolicy
	kratosPath := ""
	if strings.HasPrefix(kratosURL, "/") {
		kratosPath = kratosURL + "/"
	} else if u, err := url.Parse(kratosURL); err == nil && u.Host != "" {
		policy = strings.Replace(policy, "connect-src 'self'", "connect-src 'self' "+u.Scheme+"://"+u.Host, 1)
	}
	index, _ := fs.ReadFile(assets, "index.html")
	started := time.Now()
	packed := &gzipCache{files: make(map[string]*gzipFile)}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsReserved(r.URL.EscapedPath()) || (kratosPath != "" && strings.HasPrefix(r.URL.Path, kratosPath)) || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")

		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name != "" && name != "index.html" && name != "README.md" {
			if f, err := assets.Open(name); err == nil {
				defer f.Close()
				if st, err := f.Stat(); err == nil && !st.IsDir() {
					if rs, ok := f.(io.ReadSeeker); ok {
						if strings.HasPrefix(name, "assets/") {
							// Vite fingerprints everything under assets/.
							h.Set("Cache-Control", "public, max-age=31536000, immutable")
						} else {
							h.Set("Cache-Control", "no-cache")
						}
						h.Set("Content-Type", contentType(name))
						if data := packed.negotiate(w, r, name, st.Size(), func() ([]byte, error) { return fs.ReadFile(assets, name) }); data != nil {
							rs = bytes.NewReader(data)
						}
						http.ServeContent(w, r, name, st.ModTime(), rs)
						return
					}
				}
			}
			// A missing fingerprinted asset is a stale page, not a route:
			// answering with HTML would be parsed as script or style.
			if name == "assets" || strings.HasPrefix(name, "assets/") || (path.Ext(name) != "" && !strings.Contains(name, "/")) {
				h.Set("Cache-Control", "no-store")
				http.NotFound(w, r)
				return
			}
		}

		h.Set("Content-Security-Policy", policy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cache-Control", "no-cache")
		h.Set("Content-Type", "text/html; charset=utf-8")
		if index == nil {
			h.Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, notBuilt)
			}
			return
		}
		page := index
		if data := packed.negotiate(w, r, "index.html", int64(len(index)), func() ([]byte, error) { return index, nil }); data != nil {
			page = data
		}
		http.ServeContent(w, r, "index.html", started, bytes.NewReader(page))
	})
}

func contentType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if t, ok := types[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

const notBuilt = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>TelegramDrive</title>
<style>body{font:15px/1.5 system-ui,sans-serif;max-width:36rem;margin:12vh auto;padding:0 1rem;color:#1f2328;background:#fbfbf9}
code{font:13px ui-monospace,monospace;background:#efefea;padding:.1em .35em;border-radius:4px}
@media (prefers-color-scheme:dark){body{color:#e6e7e9;background:#1b1d21}code{background:#2a2d33}}</style></head>
<body><h1 style="font-size:20px">Web UI not built</h1>
<p>This binary was compiled without the web interface. The API, WebDAV and S3 endpoints work normally.</p>
<p>Build it with <code>cd web &amp;&amp; npm ci &amp;&amp; npm run build</code>, then rebuild the binary.</p></body></html>
`
