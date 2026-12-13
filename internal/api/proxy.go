package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
)

const proxyKey = "telegram.proxy"

func (s *server) initProxy(logger *slog.Logger) {
	p, err := s.loadProxy()
	if err != nil {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("cannot load Telegram proxy, Telegram connections disabled until reconfigured", "error", err)
		p = gotd.ProxyConfig{Type: "invalid"}
	}
	s.applyProxy(p)
}

func (s *server) loadProxy() (gotd.ProxyConfig, error) {
	if s.config.Source(proxyKey) != "" {
		return s.config.Telegram.Proxy.Normalize()
	}
	var raw string
	var p gotd.ProxyConfig
	err := s.db.QueryRowContext(context.Background(), s.db.Rebind("SELECT value_json FROM settings WHERE key = ?"), proxyKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return p.Normalize()
	}
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal([]byte(raw), &p); err != nil || p.Type == "" {
		return p, errors.New("invalid stored proxy")
	}
	return p.Normalize()
}

func (s *server) applyProxy(p gotd.ProxyConfig) {
	if remote, ok := s.storage.(*gotd.Storage); ok {
		remote.SetProxy(p)
	}
	s.proxy = p
}

func (s *server) proxyResponse(w http.ResponseWriter, p gotd.ProxyConfig) {
	var source *string
	if v := s.config.Source(proxyKey); v != "" {
		source = &v
	}
	respond(w, http.StatusOK, map[string]any{
		"type": p.Type, "host": p.Host, "port": p.Port, "username": p.Username,
		"has_password": p.Password != "", "has_secret": p.Secret != "", "locked": source != nil, "source": source,
	})
}

func (s *server) getProxy(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	s.proxyMu.Lock()
	p := s.proxy
	s.proxyMu.Unlock()
	if p.Type == "invalid" {
		problem(w, 500, "internal", "Cannot load Telegram proxy")
		return
	}
	s.proxyResponse(w, p)
}

func (s *server) putProxy(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	if s.config.Source(proxyKey) != "" {
		problem(w, 409, "locked_setting", "Telegram proxy is locked")
		return
	}
	var body struct {
		gotd.ProxyConfig
		ClearPassword bool `json:"clear_password"`
		ClearSecret   bool `json:"clear_secret"`
	}
	if !decode(w, r, &body) {
		return
	}
	// Serialize credential preservation, persistence and publication to the pool.
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	p := body.ProxyConfig
	sameHost := p.Type == s.proxy.Type && p.Host == s.proxy.Host
	if body.ClearPassword {
		p.Password = ""
	} else if p.Password == "" && sameHost && p.Username == s.proxy.Username {
		p.Password = s.proxy.Password
	}
	if body.ClearSecret {
		p.Secret = ""
	} else if p.Secret == "" && sameHost {
		p.Secret = s.proxy.Secret
	}
	p, err := p.Normalize()
	if err != nil || body.Type == "" {
		problem(w, 400, "invalid_setting", "Invalid Telegram proxy configuration")
		return
	}
	raw, err := json.Marshal(p)
	if err == nil {
		_, err = s.db.ExecContext(r.Context(), s.db.Rebind(`INSERT INTO settings (key,value_json,updated_at)
 VALUES (?,?,?) ON CONFLICT (key) DO UPDATE SET value_json=excluded.value_json,updated_at=excluded.updated_at`), proxyKey, string(raw), time.Now().UTC())
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	s.applyProxy(p)
	s.proxyResponse(w, p)
}
