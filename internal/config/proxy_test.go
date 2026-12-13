package config

import (
	"strings"
	"testing"
)

func TestProxyLoad(t *testing.T) {
	path := writeConfig(t, "telegram:\n  proxy:\n    type: socks5\n    host: example.org\n    port: 1080\n")
	cfg, err := Load(path)
	if err != nil || cfg.Source("telegram.proxy") != "file" || cfg.Telegram.Proxy.Port != 1080 {
		t.Fatalf("file proxy: %v", err)
	}
	t.Setenv("TELEGRAMDRIVE_TELEGRAM_PROXY_PORT", "8080")
	cfg, err = Load(path)
	if err != nil || cfg.Source("telegram.proxy") != "env" || cfg.Telegram.Proxy.Port != 8080 || cfg.Source("telegram.proxy.host") != "file" {
		t.Fatalf("env proxy: %v", err)
	}
	t.Setenv("TELEGRAMDRIVE_TELEGRAM_PROXY_PORT", "")
	if _, err = Load(path); err == nil {
		t.Fatal("accepted empty environment variable")
	}
}

func TestProxyLegacy(t *testing.T) {
	cfg, err := Load(writeConfig(t, "telegram:\n  proxy: socks5://user:pass@example.org:1080\n"))
	if err != nil || cfg.Telegram.Proxy.Username != "user" || cfg.Telegram.Proxy.Password != "pass" || cfg.Source("telegram.proxy") != "file" {
		t.Fatalf("legacy URL: %v", err)
	}
}

func TestProxyInvalid(t *testing.T) {
	_, err := Load(writeConfig(t, "telegram:\n  proxy: {type: mtproxy, host: proxy.example, port: 443, secret: badsecret}\n"))
	if err == nil || strings.Contains(err.Error(), "badsecret") {
		t.Fatal("invalid secret accepted or leaked")
	}
}
