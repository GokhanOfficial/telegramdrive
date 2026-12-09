package gotd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

// Account ids of the live environment.
const (
	LiveBot  tg.AccountID = 1
	LiveUser tg.AccountID = 2
)

// LiveEnv is a Storage signed in with the developer credentials of the
// secrets directory (~/.config/telegramdrive/secrets), for live tests and
// spikes against real Telegram:
//
//   - telegram.env: TG_API_ID, TG_API_HASH;
//   - bot.env: TG_BOT_TOKEN, a bot that is an admin of the test channel;
//   - channel.env: TG_TEST_CHANNEL_ID, the bare id of the test channel;
//   - user.session: a Telethon session of a user in the test channel.
//
// The bot's gotd session is kept in bot.gotd.json (mode 0600) so that runs
// reuse its login; the user session is never written anywhere.
type LiveEnv struct {
	Storage *Storage
	Bot     tg.AccountID
	User    tg.AccountID
	Peer    tg.Peer
}

// SecretsDir is the directory LoadLiveEnv reads.
func SecretsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "telegramdrive", "secrets"), nil
}

// LoadLiveEnv reads the secrets directory and returns a Storage for its
// accounts. Clients connect on first use; Close the Storage when done.
// Errors never include secret values. tune, if given, adjusts the Config
// (e.g. concurrency limits) before the Storage is made.
func LoadLiveEnv(ctx context.Context, tune ...func(*Config)) (*LiveEnv, error) {
	dir, err := SecretsDir()
	if err != nil {
		return nil, fmt.Errorf("tg/gotd: live env: %w", err)
	}
	app, err := readEnvFile(filepath.Join(dir, "telegram.env"))
	if err != nil {
		return nil, err
	}
	bot, err := readEnvFile(filepath.Join(dir, "bot.env"))
	if err != nil {
		return nil, err
	}
	ch, err := readEnvFile(filepath.Join(dir, "channel.env"))
	if err != nil {
		return nil, err
	}
	appID, err := strconv.Atoi(app["TG_API_ID"])
	if err != nil {
		return nil, errors.New("tg/gotd: live env: TG_API_ID missing or not a number")
	}
	if app["TG_API_HASH"] == "" || bot["TG_BOT_TOKEN"] == "" {
		return nil, errors.New("tg/gotd: live env: TG_API_HASH or TG_BOT_TOKEN missing")
	}
	channel, err := strconv.ParseInt(strings.TrimPrefix(ch["TG_TEST_CHANNEL_ID"], "-100"), 10, 64)
	if err != nil || channel <= 0 {
		return nil, errors.New("tg/gotd: live env: TG_TEST_CHANNEL_ID missing or not a bare channel id")
	}
	user, err := session.ParseTelethonFile(filepath.Join(dir, "user.session"))
	if err != nil {
		return nil, fmt.Errorf("tg/gotd: live env: user.session: %w", err)
	}
	userJSON, err := ToGotd(user)
	if err != nil {
		return nil, fmt.Errorf("tg/gotd: live env: user.session: %w", err)
	}
	creds := &liveCreds{
		botToken:   bot["TG_BOT_TOKEN"],
		botSession: filepath.Join(dir, "bot.gotd.json"),
		user:       userJSON,
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cfg := Config{
		AppID:         appID,
		AppHash:       app["TG_API_HASH"],
		DeviceModel:   "TelegramDrive",
		SystemVersion: runtime.GOOS,
		AppVersion:    "dev",
	}
	for _, f := range tune {
		f(&cfg)
	}
	s := New(cfg, creds, log)
	return &LiveEnv{Storage: s, Bot: LiveBot, User: LiveUser, Peer: tg.Peer{ChannelID: channel}}, nil
}

// liveCreds is the CredentialSource of LoadLiveEnv.
type liveCreds struct {
	botToken   string
	botSession string // path of the bot's gotd session

	mu   sync.Mutex
	user []byte // gotd session JSON of the user, kept in memory only
}

func (c *liveCreds) Credentials(ctx context.Context, id tg.AccountID) (Credentials, error) {
	switch id {
	case LiveBot:
		b, err := os.ReadFile(c.botSession)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Credentials{}, err
		}
		return Credentials{BotToken: c.botToken, Session: b}, nil
	case LiveUser:
		c.mu.Lock()
		defer c.mu.Unlock()
		return Credentials{Session: append([]byte(nil), c.user...)}, nil
	}
	return Credentials{}, fmt.Errorf("tg/gotd: live env: unknown account %d", id)
}

func (c *liveCreds) SaveSession(ctx context.Context, id tg.AccountID, gotdJSON []byte) error {
	switch id {
	case LiveBot:
		return writeFileAtomic(c.botSession, gotdJSON)
	case LiveUser:
		c.mu.Lock()
		defer c.mu.Unlock()
		c.user = append([]byte(nil), gotdJSON...)
		return nil
	}
	return fmt.Errorf("tg/gotd: live env: unknown account %d", id)
}

// writeFileAtomic replaces path with data, mode 0600.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readEnvFile reads KEY=VALUE lines; blank lines, comments and an
// "export " prefix are ignored, and surrounding quotes are removed.
func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("tg/gotd: live env: %w", err)
	}
	defer f.Close()
	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("tg/gotd: live env: read %s: %w", filepath.Base(path), err)
	}
	return out, nil
}
