package gotd

import (
	"encoding/hex"
	"errors"
	"net"
	"strconv"

	"github.com/gotd/td/telegram/dcs"
	"golang.org/x/net/proxy"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
)

type ProxyConfig = config.TelegramProxyConfig

// SetProxy invalidates the pool on a route change. Invalid settings fail
// closed, including when a stored configuration cannot be read at startup.
func (s *Storage) SetProxy(p ProxyConfig) {
	p, err := p.Normalize()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.proxyErr == nil && s.proxyConfig == p {
		return
	}
	s.proxyConfig, s.proxyErr = p, err
	for _, a := range s.accounts {
		s.retireLocked(a)
	}
}

func (s *Storage) resolver() (dcs.Resolver, error) {
	s.mu.Lock()
	p, err := s.proxyConfig, s.proxyErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	addr := net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
	switch p.Type {
	case "mtproxy":
		secret, _ := hex.DecodeString(p.Secret) // validated before publication
		resolver, err := dcs.MTProxy(addr, secret, dcs.MTProxyOptions{})
		if err != nil {
			return nil, errors.New("invalid MTProxy configuration")
		}
		return resolver, nil
	case "socks5":
		var auth *proxy.Auth
		if p.Username != "" || p.Password != "" {
			auth = &proxy.Auth{User: p.Username, Password: p.Password}
		}
		d, err := proxy.SOCKS5("tcp", addr, auth, &net.Dialer{})
		if err != nil {
			return nil, errors.New("cannot create SOCKS5 dialer")
		}
		cd, ok := d.(proxy.ContextDialer)
		if !ok {
			return nil, errors.New("SOCKS5 dialer does not support contexts")
		}
		return dcs.Plain(dcs.PlainOptions{Dial: cd.DialContext}), nil
	default:
		return dcs.DefaultResolver(), nil
	}
}
