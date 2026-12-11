package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
)

var phonePattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

type phoneAuthenticator interface {
	StartPhoneLogin(context.Context, string, int, string) (gotd.PhoneChallenge, error)
	CompletePhoneLogin(context.Context, *gotd.PhoneChallenge, string, string, int, string) (tg.SelfInfo, error)
}

type phoneLogin struct {
	login       gotd.PhoneChallenge
	session     string
	actor       string
	owner       int64
	ownerFilter int64
	appID       int
	appHash     string
	label       string
	expires     time.Time
	inUse       bool
	attempts    int
}

func (s *server) startPhone(w http.ResponseWriter, r *http.Request, u user, session string) {
	remote, ok := s.storage.(phoneAuthenticator)
	if !ok {
		problem(w, http.StatusConflict, "remote_required", "Phone login requires the Telegram backend")
		return
	}
	var body struct {
		Phone string `json:"phone"`
		Label string `json:"label"`
		Owner string `json:"owner_user_id"`
		telegramAPIInput
	}
	if !decode(w, r, &body) {
		return
	}
	if !phonePattern.MatchString(body.Phone) || len(body.Label) > 128 {
		problem(w, http.StatusBadRequest, "invalid_phone", "Use an international phone number")
		return
	}
	appID, appHash, ok := s.validateTelegramAPI(w, body.telegramAPIInput)
	if !ok {
		return
	}
	owner, ok := s.accountOwner(w, r, u, body.Owner)
	if !ok {
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	s.phoneMu.Lock()
	now := time.Now()
	for key, entry := range s.phoneLogins {
		if !entry.inUse && !entry.expires.After(now) {
			delete(s.phoneLogins, key)
		}
	}
	if len(s.phoneLogins) >= 16 {
		s.phoneMu.Unlock()
		problem(w, http.StatusTooManyRequests, "login_busy", "Too many active Telegram login attempts")
		return
	}
	var raw [24]byte
	rand.Read(raw[:])
	id := hex.EncodeToString(raw[:])
	entry := &phoneLogin{session: session, label: body.Label, actor: u.ID, owner: owner,
		ownerFilter: storageOwnerFilter(r, u), appID: appID, appHash: appHash, expires: now.Add(10 * time.Minute), inUse: true}
	s.phoneLogins[id] = entry
	s.phoneMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	challenge, err := remote.StartPhoneLogin(ctx, body.Phone, entry.appID, entry.appHash)
	s.phoneMu.Lock()
	entry.inUse, entry.login = false, challenge
	if err != nil {
		delete(s.phoneLogins, id)
	}
	s.phoneMu.Unlock()
	if err != nil {
		telegramProblem(w, err)
		return
	}
	respond(w, http.StatusCreated, map[string]any{"id": id, "step": "code", "expires_at": entry.expires.UTC()})
}

func (s *server) completePhone(w http.ResponseWriter, r *http.Request, u user, session string) {
	remote, ok := s.storage.(phoneAuthenticator)
	if !ok {
		problem(w, http.StatusConflict, "remote_required", "Phone login requires the Telegram backend")
		return
	}
	var body struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Code) > 16 || len(body.Password) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_login", "Invalid Telegram login input")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	id := r.PathValue("id")
	s.phoneMu.Lock()
	entry := s.phoneLogins[id]
	if entry == nil || entry.session != session || entry.actor != u.ID || entry.ownerFilter != storageOwnerFilter(r, u) || !entry.expires.After(time.Now()) {
		s.phoneMu.Unlock()
		problem(w, http.StatusNotFound, "login_expired", "Telegram login expired")
		return
	}
	if entry.inUse {
		s.phoneMu.Unlock()
		problem(w, http.StatusConflict, "login_busy", "Telegram login is already being checked")
		return
	}
	entry.inUse = true
	entry.attempts++
	s.phoneMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	info, err := remote.CompletePhoneLogin(ctx, &entry.login, body.Code, body.Password, entry.appID, entry.appHash)
	s.phoneMu.Lock()
	entry.inUse = false
	if err == nil || entry.attempts >= 5 {
		delete(s.phoneLogins, id)
	}
	s.phoneMu.Unlock()
	switch {
	case errors.Is(err, gotd.ErrPhonePasswordRequired):
		respond(w, http.StatusAccepted, map[string]any{"id": id, "step": "password"})
	case errors.Is(err, gotd.ErrPhoneCodeInvalid), errors.Is(err, gotd.ErrPhonePasswordInvalid):
		problem(w, http.StatusBadRequest, "invalid_telegram_login", "Telegram rejected the code or password")
	case err != nil:
		telegramProblem(w, err)
	case !info.Premium || info.Bot:
		problem(w, http.StatusBadRequest, "ineligible_account", "User sessions must have active Telegram Premium")
	default:
		raw, fingerprint, err := gotd.ValidateUserSession(ctx, entry.login.Session)
		if err != nil {
			failed(w, r, err)
			return
		}
		defer clear(raw)
		sealed, err := s.credentials.seal(storedCredential{Session: raw, AppID: entry.appID, AppHash: entry.appHash})
		if err != nil {
			failed(w, r, err)
			return
		}
		s.persistAccount(w, r, entry.owner, "user", entry.label, fingerprint, sealed, info)
	}
}
