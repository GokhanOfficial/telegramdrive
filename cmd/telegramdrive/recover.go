package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/recover"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

type recoveryCredentials struct{ value gotd.Credentials }

func (c recoveryCredentials) Credentials(context.Context, tg.AccountID) (gotd.Credentials, error) {
	return c.value, nil
}
func (recoveryCredentials) SaveSession(context.Context, tg.AccountID, []byte) error { return nil }

func newRecoverCmd() *cobra.Command {
	var configPath, dbPath, tokenPath, sessionPath, passphrasePath, keyPath string
	var channels []string
	var tops []string
	cmd := &cobra.Command{Use: "recover", Short: "Rebuild a new database from Telegram channel documents", Args: cobra.NoArgs}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if dbPath == "" || len(channels) == 0 {
			return errors.New("recover requires --db and at least one --channel")
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			return err
		}
		opts := recover.Options{Tops: make(map[int64]int)}
		for _, raw := range channels {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id <= 0 {
				return errors.New("recover requires positive bare Telegram channel IDs")
			}
			opts.Channels = append(opts.Channels, id)
		}
		for _, choice := range tops {
			key, value, ok := strings.Cut(choice, "=")
			id, idErr := strconv.ParseInt(key, 10, 64)
			top, topErr := strconv.ParseInt(value, 10, 32)
			if !ok || idErr != nil || topErr != nil || id <= 0 || top < 0 {
				return errors.New("--top expects CHANNEL_ID=MESSAGE_ID")
			}
			opts.Tops[id] = int(top)
		}
		if passphrasePath != "" {
			secret, err := readRecoverySecret(passphrasePath)
			if err != nil {
				return err
			}
			opts.Passphrase = strings.TrimSuffix(strings.TrimSuffix(string(secret), "\n"), "\r")
			clear(secret)
		}
		if keyPath != "" || !cfg.Crypto.RequireUnlock {
			if keyPath == "" {
				keyPath = filepath.Join(filepath.Dir(dbPath), "master.key")
			}
			opts.SaveKey = func(key tgcrypto.MasterKey) error { return writeRecoveryKey(keyPath, key) }
		}
		var storage tg.Storage
		if cfg.Telegram.Backend == "fake" {
			storage = fake.New(fake.Options{Dir: filepath.Join(cfg.DataDir, "telegram-fake")})
		} else {
			if (tokenPath == "") == (sessionPath == "") || cfg.Telegram.AppID == 0 || cfg.Telegram.AppHash == "" {
				return errors.New("remote recovery requires Telegram API credentials and exactly one of --bot-token or --session")
			}
			var creds gotd.Credentials
			if tokenPath != "" {
				secret, err := readRecoverySecret(tokenPath)
				if err != nil {
					return err
				}
				creds.BotToken = strings.TrimSpace(string(secret))
				clear(secret)
			} else {
				imported, err := session.ParseTelethonFile(sessionPath)
				if err != nil {
					secret, readErr := readRecoverySecret(sessionPath)
					if readErr != nil {
						return readErr
					}
					imported, err = session.ParseString(string(secret))
					clear(secret)
				}
				if err != nil {
					return errors.New("invalid Telegram session file")
				}
				creds.Session, err = gotd.ToGotd(imported)
				if err != nil {
					return err
				}
			}
			remote := gotd.New(gotd.Config{AppID: cfg.Telegram.AppID, AppHash: cfg.Telegram.AppHash},
				recoveryCredentials{creds}, newLogger(cfg.Log.Level))
			defer remote.Close()
			remote.SetProxy(cfg.Telegram.Proxy)
			storage = remote
		}
		file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return fmt.Errorf("create recovery database: %w", err)
		}
		if err := file.Close(); err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		d, err := db.Open(ctx, "sqlite", dbPath)
		if err != nil {
			return err
		}
		defer d.Close()
		result, err := recover.Run(ctx, d, storage, 1, opts)
		fmt.Fprintf(cmd.OutOrStdout(), "Recovered %d files, skipped %d older versions replaced by a newer file and %d invalid or conflicting entries\n",
			result.Files, result.Superseded, result.Skipped)
		return err
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to a YAML config file")
	cmd.Flags().StringVar(&dbPath, "db", "", "new SQLite database path")
	cmd.Flags().StringSliceVar(&channels, "channel", nil, "bare Telegram channel IDs")
	cmd.Flags().StringSliceVar(&tops, "top", nil, "optional exact high-water marks as CHANNEL_ID=MESSAGE_ID")
	cmd.Flags().StringVar(&tokenPath, "bot-token", "", "file containing the bot token")
	cmd.Flags().StringVar(&sessionPath, "session", "", "Telethon database or file containing an exported session string")
	cmd.Flags().StringVar(&passphrasePath, "passphrase", "", "file containing the encryption passphrase")
	cmd.Flags().StringVar(&keyPath, "key-file", "", "path for the recovered master key (default beside database)")
	return cmd
}

func readRecoverySecret(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return nil, errors.New("credential must be a regular file no larger than 64 KiB")
	}
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

func writeRecoveryKey(path string, key tgcrypto.MasterKey) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_EXCL|os.O_CREATE, 0600)
	if err != nil {
		return fmt.Errorf("create recovered master key: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(key[:]); err != nil {
		return err
	}
	return f.Sync()
}
