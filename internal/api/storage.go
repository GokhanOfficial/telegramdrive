package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

type storedCredential struct {
	BotToken string `json:"bot_token,omitempty"`
	Session  []byte `json:"session,omitempty"`
}

type credentialStore struct {
	db        *db.DB
	keyFile   string
	nextProbe atomic.Int64
	mu        sync.Mutex
	probes    map[tg.AccountID]storedCredential
}

func (c *credentialStore) Credentials(ctx context.Context, id tg.AccountID) (gotd.Credentials, error) {
	var creds storedCredential
	if id < 0 {
		c.mu.Lock()
		creds = c.probes[id]
		c.mu.Unlock()
	} else {
		var err error
		creds, err = c.read(ctx, id)
		if err != nil {
			return gotd.Credentials{}, err
		}
	}
	return gotd.Credentials{BotToken: creds.BotToken, Session: creds.Session}, nil
}

func (c *credentialStore) read(ctx context.Context, id tg.AccountID) (storedCredential, error) {
	var creds storedCredential
	var sealed []byte
	if err := c.db.QueryRowContext(ctx, c.db.Rebind("SELECT session_enc FROM accounts WHERE id = ? AND enabled = TRUE"),
		id).Scan(&sealed); err != nil {
		return creds, err
	}
	key, err := loadKey(c.keyFile)
	if err != nil {
		return creds, err
	}
	plain, err := session.Open(key, sealed)
	if err != nil {
		return creds, err
	}
	defer clear(plain)
	if json.Unmarshal(plain, &creds) != nil {
		return creds, errors.New("invalid stored account credentials")
	}
	return creds, nil
}

func (c *credentialStore) seal(creds storedCredential) ([]byte, error) {
	key, err := loadOrCreateKey(c.keyFile)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(creds)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return session.Seal(key, plain)
}

func (c *credentialStore) SaveSession(ctx context.Context, id tg.AccountID, data []byte) error {
	if id < 0 {
		c.mu.Lock()
		defer c.mu.Unlock()
		if creds, ok := c.probes[id]; ok {
			creds.Session = append([]byte(nil), data...)
			c.probes[id] = creds
		}
		return nil
	}
	creds, err := c.read(ctx, id)
	if err != nil {
		return err
	}
	creds.Session = data
	sealed, err := c.seal(creds)
	if err != nil {
		return err
	}
	_, err = c.db.ExecContext(ctx, c.db.Rebind("UPDATE accounts SET session_enc = ? WHERE id = ? AND enabled = TRUE"),
		sealed, id)
	return err
}

func (s *server) initStorage(cfg *config.Config, logger *slog.Logger) {
	s.credentials = &credentialStore{db: s.db, keyFile: filepath.Join(cfg.DataDir, "telegram-sessions.key"),
		probes: make(map[tg.AccountID]storedCredential)}
	if cfg.Telegram.Backend == "fake" {
		s.storage = fake.New(fake.Options{Dir: filepath.Join(cfg.DataDir, "telegram-fake")})
		return
	}
	client := gotd.New(gotd.Config{AppID: cfg.Telegram.AppID, AppHash: cfg.Telegram.AppHash, Proxy: cfg.Telegram.Proxy}, s.credentials, logger)
	s.storage = client
	s.forget = client.Forget
	s.closeStorage = client.Close
}

func (c *credentialStore) RequestRate(ctx context.Context, id tg.AccountID) (float64, error) {
	if id < 0 {
		return 0, nil
	}
	var rate float64
	err := c.db.QueryRowContext(ctx, c.db.Rebind("SELECT COALESCE(rps,0) FROM accounts WHERE id = ?"), id).Scan(&rate)
	return rate, err
}
