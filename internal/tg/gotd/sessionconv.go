// Package gotd is the MTProto backend of tg.Storage, built on github.com/gotd/td.
package gotd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	tdcrypto "github.com/gotd/td/crypto"
	tdsession "github.com/gotd/td/session"

	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

// ToGotd converts an imported session into the JSON that gotd's
// session.Loader reads from a session.Storage. It marshals through gotd's own
// Loader.Save, so the format follows gotd.
func ToGotd(d session.Data) ([]byte, error) {
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("gotd: session: %w", err)
	}
	key := tdcrypto.Key(d.AuthKey).WithID()
	storage := new(tdsession.StorageMemory)
	loader := tdsession.Loader{Storage: storage}
	if err := loader.Save(context.Background(), &tdsession.Data{
		DC:        d.DC,
		Addr:      net.JoinHostPort(d.Addr, strconv.Itoa(d.Port)),
		AuthKey:   key.Value[:],
		AuthKeyID: key.ID[:],
		UserID:    d.UserID,
		Bot:       d.Bot,
	}); err != nil {
		return nil, fmt.Errorf("gotd: session: %w", err)
	}
	return storage.Bytes(nil)
}

// ImportUserSession converts a Telethon or Pyrogram string or validates a
// gotd JSON session. The fingerprint detects the same auth key locally
// before attempting to connect another client with it.
func ImportUserSession(ctx context.Context, input string) (raw []byte, fingerprint string, err error) {
	if !strings.HasPrefix(strings.TrimSpace(input), "{") {
		data, err := session.ParseString(input)
		if err != nil || data.Bot {
			return nil, "", errors.New("invalid Telegram user session")
		}
		raw, err = ToGotd(data)
		if err != nil {
			return nil, "", err
		}
	} else {
		raw = []byte(input)
	}
	return ValidateUserSession(ctx, raw)
}

func ValidateUserSession(ctx context.Context, raw []byte) ([]byte, string, error) {
	storage := new(tdsession.StorageMemory)
	if err := storage.StoreSession(ctx, raw); err != nil {
		return nil, "", err
	}
	loader := tdsession.Loader{Storage: storage}
	data, err := loader.Load(ctx)
	if err != nil || data.Bot || data.Config.TestMode || data.DC < 1 || data.DC > 5 || len(data.AuthKey) != len(tdcrypto.Key{}) {
		return nil, "", errors.New("invalid Telegram user session")
	}
	var key tdcrypto.Key
	copy(key[:], data.AuthKey)
	id := key.ID()
	if key == (tdcrypto.Key{}) || !bytes.Equal(data.AuthKeyID, id[:]) {
		return nil, "", errors.New("invalid Telegram session key")
	}
	// DC routes come from the configured production resolver.
	data.Addr = ""
	data.Config = tdsession.Config{}
	for dc := range data.DCs {
		if dc < 1 || dc > 5 {
			delete(data.DCs, dc)
		}
	}
	if err := loader.Save(ctx, data); err != nil {
		return nil, "", err
	}
	normalized, err := storage.Bytes(nil)
	return normalized, fmt.Sprintf("%x", sha256.Sum256(key[:])), err
}
