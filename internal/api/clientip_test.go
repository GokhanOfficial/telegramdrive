package api

import (
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	cases := []struct {
		name, peer, realIP, xff, want string
	}{
		{"traefik sets visitor", "10.250.0.24:5000", "203.0.113.7", "", "203.0.113.7"},
		{"xff ignored", "10.250.0.24:5000", "", "198.51.100.1", "10.250.0.24"},
		{"ipv6 visitor", "172.18.0.2:1", " 2001:DB8::1 ", "", "2001:db8::1"},
		{"public peer header ignored", "198.51.100.9:1", "203.0.113.7", "", "198.51.100.9"},
		{"garbage header", "10.0.0.2:1", "not-an-ip", "", "10.0.0.2"},
		{"list header rejected", "10.0.0.2:1", "203.0.113.7, 203.0.113.8", "", "10.0.0.2"},
		{"no port peer", "192.168.1.5", "203.0.113.7", "", "203.0.113.7"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = c.peer
		if c.realIP != "" {
			r.Header.Set("X-Real-IP", c.realIP)
		}
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}
