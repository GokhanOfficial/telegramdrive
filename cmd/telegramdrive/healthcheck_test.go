package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func runHealthcheck(t *testing.T, args ...string) error {
	t.Helper()
	cmd := newRootCmd()
	cmd.SetArgs(append([]string{"healthcheck"}, args...))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return cmd.Execute()
}

func TestHealthcheckSucceedsOnOK(t *testing.T) {
	srv := httptest.NewServer(newHandler())
	defer srv.Close()

	if err := runHealthcheck(t, "--url", srv.URL+"/healthz"); err != nil {
		t.Fatalf("healthcheck against a healthy server: %v (want nil, exit 0)", err)
	}
}

func TestHealthcheckFailsOnNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	if err := runHealthcheck(t, "--url", srv.URL+"/healthz"); err == nil {
		t.Fatal("healthcheck against a 503 server returned nil, want an error (exit 1)")
	}
}

func TestHealthcheckFailsWhenUnreachable(t *testing.T) {
	srv := httptest.NewServer(newHandler())
	url := srv.URL + "/healthz"
	srv.Close()

	if err := runHealthcheck(t, "--url", url, "--timeout", "1s"); err == nil {
		t.Fatal("healthcheck against a closed server returned nil, want an error (exit 1)")
	}
}

func TestHealthcheckUsesConfiguredAddress(t *testing.T) {
	srv := httptest.NewServer(newHandler())
	defer srv.Close()

	t.Setenv("TELEGRAMDRIVE_HTTP_ADDRESS", srv.Listener.Addr().String())
	if err := runHealthcheck(t); err != nil {
		t.Fatalf("healthcheck using TELEGRAMDRIVE_HTTP_ADDRESS: %v", err)
	}
}

func TestHealthURL(t *testing.T) {
	tests := []struct {
		addr string
		want string
	}{
		{"127.0.0.1:8080", "http://127.0.0.1:8080/healthz"},
		{"0.0.0.0:8080", "http://127.0.0.1:8080/healthz"},
		{":9000", "http://127.0.0.1:9000/healthz"},
		{"[::]:8080", "http://[::1]:8080/healthz"},
		{"localhost:8080", "http://localhost:8080/healthz"},
	}
	for _, tt := range tests {
		got, err := healthURL(tt.addr)
		if err != nil {
			t.Errorf("healthURL(%q): %v", tt.addr, err)
			continue
		}
		if got != tt.want {
			t.Errorf("healthURL(%q) = %q, want %q", tt.addr, got, tt.want)
		}
	}
	if _, err := healthURL("no-port"); err == nil {
		t.Error("healthURL(\"no-port\") returned nil error")
	}
}
