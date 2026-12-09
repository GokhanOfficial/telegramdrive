package gotd

import (
	"context"
	"errors"
	"time"

	tdsession "github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// RunQRLogin keeps an isolated client connected while Telegram rotates the
// token, waits for a scan, migrates DC if needed, and checks any 2FA password.
func (s *Storage) RunQRLogin(ctx context.Context, show func(string, time.Time), password func(context.Context, bool) (string, error)) (tg.SelfInfo, []byte, error) {
	var info tg.SelfInfo
	if s.cfg.AppID < 1 || s.cfg.AppHash == "" {
		return info, nil, errors.New("Telegram API credentials are missing")
	}
	resolver, err := s.resolver()
	if err != nil {
		return info, nil, err
	}
	memory := new(tdsession.StorageMemory)
	dispatcher := tdtg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)
	client := telegram.NewClient(s.cfg.AppID, s.cfg.AppHash, telegram.Options{
		SessionStorage: memory,
		Resolver:       resolver,
		UpdateHandler:  dispatcher,
	})
	err = client.Run(ctx, func(ctx context.Context) error {
		authorization, err := client.QR().Auth(ctx, loggedIn, func(_ context.Context, token qrlogin.Token) error {
			show(token.URL(), token.Expires())
			return nil
		})
		if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
			authorization, err = checkQRPassword(ctx, client.Auth().Password, password)
		}
		if err != nil {
			return err
		}
		user, ok := authorization.User.AsNotEmpty()
		if !ok {
			return tg.ErrAuthRevoked
		}
		info = tg.SelfInfo{ID: user.ID, Username: user.Username, Bot: user.Bot, Premium: user.Premium}
		return nil
	})
	if err != nil {
		return info, nil, mapErr(err)
	}
	raw, err := memory.Bytes(nil)
	return info, raw, err
}

// gotd normalizes a wrong SRP password to auth.ErrPasswordInvalid.
func loginPasswordInvalid(err error) bool {
	return errors.Is(err, auth.ErrPasswordInvalid) || tgerr.Is(err, "PASSWORD_HASH_INVALID")
}

func checkQRPassword(ctx context.Context, check func(context.Context, string) (*tdtg.AuthAuthorization, error), password func(context.Context, bool) (string, error)) (*tdtg.AuthAuthorization, error) {
	for invalid := false; ; invalid = true {
		input, err := password(ctx, invalid)
		if err != nil {
			return nil, err
		}
		authorization, err := check(ctx, input)
		if !loginPasswordInvalid(err) {
			return authorization, err
		}
	}
}
