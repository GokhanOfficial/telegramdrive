package gotd

import (
	"context"
	"strings"
	"testing"
)

func TestProxyResolver(t *testing.T) {
	s := New(Config{}, nil, nil)
	defer s.Close()
	base := strings.Repeat("12", 16)
	for _, p := range []ProxyConfig{
		{}, {Type: "none"}, {Type: "socks5", Host: "localhost", Port: 1080}, {Type: "socks5", Host: "::1", Port: 1080, Username: "test", Password: "pass"},
	} {
		s.SetProxy(p)
		if r, err := s.resolver(); err != nil || r == nil {
			t.Fatalf("%s resolver: %v", p.Type, err)
		}
	}
	for _, secret := range []string{base, "dd" + base, "ee" + base, "ee" + base + "616263"} {
		s.SetProxy(ProxyConfig{Type: "mtproxy", Host: "localhost", Port: 443, Secret: secret})
		if r, err := s.resolver(); err != nil || r == nil {
			t.Fatalf("MTProxy: %v", err)
		}
	}
	for _, secret := range []string{"", "badsecret", "ab" + base, base + "0", "dd" + base + "00", strings.Repeat("zz", 16)} {
		s.SetProxy(ProxyConfig{Type: "mtproxy", Host: "localhost", Port: 443, Secret: secret})
		if r, err := s.resolver(); err == nil || r != nil || secret != "" && strings.Contains(err.Error(), secret) {
			t.Fatal("invalid secret accepted or leaked")
		}
	}
}

func TestProxyRetiresPool(t *testing.T) {
	s := New(Config{}, nil, nil)
	defer s.Close()
	closed := make(chan struct{}, 2)
	s.connect = func(_ context.Context, a *account) error {
		a.closeFn = func() error { closed <- struct{}{}; return nil }
		return nil
	}
	acquire := func() *account {
		a, err := s.acquire(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		s.release(a)
		return a
	}
	first := acquire()
	s.SetProxy(ProxyConfig{Type: "none"})
	if acquire() != first {
		t.Fatal("unchanged route retired client")
	}
	s.SetProxy(ProxyConfig{Type: "socks5", Host: "localhost", Port: 1080})
	if acquire() == first || len(closed) != 1 {
		t.Fatal("client not retired before replacement")
	}
}
