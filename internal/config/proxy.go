package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

type TelegramProxyConfig struct {
	Type     string `koanf:"type" yaml:"type" json:"type"`
	Host     string `koanf:"host" yaml:"host" json:"host"`
	Port     int    `koanf:"port" yaml:"port" json:"port"`
	Username string `koanf:"username" yaml:"username" json:"username,omitempty"`
	Password string `koanf:"password" yaml:"password" json:"password,omitempty"`
	Secret   string `koanf:"secret" yaml:"secret" json:"secret,omitempty"`
}

// Normalize drops unused credentials and validates without quoting sensitive input.
func (p TelegramProxyConfig) Normalize() (TelegramProxyConfig, error) {
	switch p.Type {
	case "":
		if p.Host != "" || p.Port != 0 || p.Username != "" || p.Password != "" || p.Secret != "" {
			return TelegramProxyConfig{}, errors.New("proxy type is required")
		}
		return TelegramProxyConfig{Type: "none"}, nil
	case "none":
		return TelegramProxyConfig{Type: "none"}, nil
	case "socks5":
		p.Secret = ""
	case "mtproxy":
		p.Username, p.Password = "", ""
		b, err := hex.DecodeString(p.Secret)
		if err != nil || !(len(b) == 16 || len(b) == 17 && b[0] == 0xdd || len(b) >= 17 && b[0] == 0xee) {
			return TelegramProxyConfig{}, errors.New("invalid MTProxy secret")
		}
	default:
		return TelegramProxyConfig{}, errors.New("invalid proxy type")
	}
	if p.Port < 1 || p.Port > 65535 || p.Host == "" ||
		strings.ContainsAny(p.Host, "/@?#[]\\") ||
		strings.IndexFunc(p.Host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 ||
		strings.Contains(p.Host, ":") && net.ParseIP(p.Host) == nil {
		return TelegramProxyConfig{}, errors.New("invalid proxy host or port")
	}
	return p, nil
}

// ParseProxyURL supports the original scalar SOCKS5 configuration.
func ParseProxyURL(raw string) (TelegramProxyConfig, error) {
	if raw == "" {
		return TelegramProxyConfig{Type: "none"}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return TelegramProxyConfig{}, errors.New("proxy: invalid URL")
	}
	if u.Scheme != "socks5" && u.Scheme != "socks5h" {
		return TelegramProxyConfig{}, fmt.Errorf("proxy %s://%s: unsupported scheme (want socks5)", u.Scheme, u.Host)
	}
	port, _ := strconv.Atoi(u.Port())
	password, _ := u.User.Password()
	return TelegramProxyConfig{Type: "socks5", Host: u.Hostname(), Port: port, Username: u.User.Username(), Password: password}.Normalize()
}
