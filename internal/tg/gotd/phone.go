package gotd

import (
	"context"
	"errors"

	tdsession "github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

var (
	ErrPhonePasswordRequired = errors.New("Telegram account password required")
	ErrPhoneCodeInvalid      = errors.New("Telegram login code invalid or expired")
	ErrPhonePasswordInvalid  = errors.New("Telegram account password invalid")
)

type PhoneChallenge struct {
	Phone         string
	CodeHash      string
	Session       []byte
	NeedsPassword bool
}

// StartPhoneLogin requests Telegram's verification code for an existing user.
func (s *Storage) StartPhoneLogin(ctx context.Context, phone string, appID int, appHash string) (PhoneChallenge, error) {
	out := PhoneChallenge{Phone: phone}
	err := s.phoneClient(ctx, appID, appHash, nil, func(c *telegram.Client) error {
		result, err := c.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
		if err != nil {
			return mapErr(err)
		}
		sent, ok := result.(*tdtg.AuthSentCode)
		if !ok || sent.PhoneCodeHash == "" {
			return ErrPhoneCodeInvalid
		}
		out.CodeHash = sent.PhoneCodeHash
		return nil
	}, &out.Session)
	return out, err
}

// CompletePhoneLogin signs an existing user in and returns serializable
// credentials. A two-factor challenge can be resumed with its password.
func (s *Storage) CompletePhoneLogin(ctx context.Context, challenge *PhoneChallenge, code, password string, appID int, appHash string) (tg.SelfInfo, error) {
	var out tg.SelfInfo
	err := s.phoneClient(ctx, appID, appHash, challenge.Session, func(c *telegram.Client) error {
		var authorization *tdtg.AuthAuthorization
		var err error
		if challenge.NeedsPassword {
			if password == "" {
				return ErrPhonePasswordRequired
			}
			authorization, err = c.Auth().Password(ctx, password)
		} else {
			authorization, err = c.Auth().SignIn(ctx, challenge.Phone, code, challenge.CodeHash)
			if errors.Is(err, auth.ErrPasswordAuthNeeded) {
				challenge.NeedsPassword = true
				return ErrPhonePasswordRequired
			}
		}
		switch {
		case tgerr.Is(err, "PHONE_CODE_INVALID", "PHONE_CODE_EXPIRED", "PHONE_CODE_EMPTY"):
			return ErrPhoneCodeInvalid
		case loginPasswordInvalid(err):
			return ErrPhonePasswordInvalid
		case err != nil:
			return mapErr(err)
		}
		u, ok := authorization.User.(*tdtg.User)
		if !ok {
			return tg.ErrAuthRevoked
		}
		out = tg.SelfInfo{ID: u.ID, Username: u.Username, Bot: u.Bot, Premium: u.Premium}
		return nil
	}, &challenge.Session)
	return out, err
}

func (s *Storage) phoneClient(ctx context.Context, appID int, appHash string, previous []byte, f func(*telegram.Client) error, output *[]byte) error {
	appID, appHash, err := s.resolveApp(appID, appHash)
	if err != nil {
		return err
	}
	resolver, err := s.resolver()
	if err != nil {
		return err
	}
	memory := new(tdsession.StorageMemory)
	if len(previous) != 0 {
		if err := memory.StoreSession(ctx, previous); err != nil {
			return err
		}
	}
	client := telegram.NewClient(appID, appHash, telegram.Options{SessionStorage: memory, Resolver: resolver})
	if err := client.Start(ctx); err != nil {
		return mapErr(err)
	}
	defer client.Close()
	err = f(client)
	if err == nil || errors.Is(err, ErrPhonePasswordRequired) {
		raw, saveErr := memory.Bytes(nil)
		if saveErr != nil {
			return saveErr
		}
		*output = raw
	}
	return err
}
