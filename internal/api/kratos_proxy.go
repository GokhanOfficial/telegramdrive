package api

import (
	"context"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const (
	kratosProxyTimeout = 15 * time.Second
	kratosProxyMaxBody = 64 << 10
)

// kratosProxy serves the bundled Kratos under a path of this origin, so the
// browser needs neither CORS nor a second hostname. Only the self-service
// calls of the web UI pass. Registration does not: accounts come from
// invitation links, which register them on the server side. The Kratos admin
// API listens on another port and cannot be reached from here.
func (s *server) kratosProxy(prefix string) http.Handler {
	target, err := url.Parse(s.config.Kratos.InternalURL)
	if err != nil { // config validates it; stay closed if it ever is not
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { authUnavailable(w) })
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, prefix)
			pr.Out.URL.RawPath = ""
			pr.SetURL(target)
			scheme := "http"
			if pr.In.TLS != nil || strings.EqualFold(pr.In.Header.Get("X-Forwarded-Proto"), "https") {
				scheme = "https"
			}
			pr.Out.Header.Set("X-Forwarded-Proto", scheme)
			pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			pr.Out.Header.Set("X-Forwarded-For", clientIP(pr.In))
			// Kratos only gets the cookies it set itself.
			pr.Out.Header.Del("Cookie")
			for _, c := range pr.In.Cookies() {
				if strings.HasPrefix(c.Name, "ory_kratos_") || strings.HasPrefix(c.Name, "csrf_token_") {
					pr.Out.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				problem(w, http.StatusRequestEntityTooLarge, "invalid_request", "The request is too large")
				return
			}
			if !errors.Is(err, context.Canceled) {
				slog.WarnContext(r.Context(), "identity server proxy failed", "error", err)
			}
			authUnavailable(w)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, prefix)
		if !kratosRouteAllowed(r.Method, path) {
			problem(w, http.StatusNotFound, "not_found", "Resource not found")
			return
		}
		if r.Method == http.MethodPost {
			// The web UI sends JSON; a plain form could come from any page.
			if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
				problem(w, http.StatusUnsupportedMediaType, "invalid_request", "Content-Type must be application/json")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, kratosProxyMaxBody)
			// Kratos has no brute-force protection of its own.
			if path == "/self-service/login" && !s.attempts.admit("login:"+clientNetwork(r), time.Now()) {
				rateLimited(w)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), kratosProxyTimeout)
		defer cancel()
		proxy.ServeHTTP(w, r.WithContext(ctx))
	})
}

func kratosRouteAllowed(method, path string) bool {
	switch method {
	case http.MethodGet:
		switch path {
		case "/self-service/login/browser", "/self-service/login/flows",
			"/self-service/settings/browser", "/self-service/settings/flows",
			"/self-service/logout/browser", "/self-service/logout",
			"/sessions", "/sessions/whoami":
			return true
		}
	case http.MethodPost:
		return path == "/self-service/login" || path == "/self-service/settings"
	case http.MethodDelete:
		id, ok := strings.CutPrefix(path, "/sessions/")
		return path == "/sessions" || ok && identityPattern.MatchString(id)
	}
	return false
}
