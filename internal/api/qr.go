package api

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
)

const (
	qrLifetime = 5 * time.Minute
	qrLimit    = 16
)

var (
	errQRIneligible    = errors.New("ineligible Telegram account")
	errQRPasswordLimit = errors.New("Telegram password attempt limit reached")
)

type qrRunner func(context.Context, int, string, func(string, time.Time), func(context.Context, bool) (string, error)) (tg.SelfInfo, []byte, error)

type qrView struct {
	ID              string     `json:"id"`
	Step            string     `json:"step"`
	Expires         time.Time  `json:"expires_at"`
	URL             string     `json:"url,omitempty"`
	TokenExpires    *time.Time `json:"token_expires_at,omitempty"`
	InvalidPassword bool       `json:"invalid_password,omitempty"`
}

// The registry and attempt fields are protected by server.qrMu.
type qrLogin struct {
	view           qrView
	session, label string
	actor          string
	owner          int64
	ownerFilter    int64
	appID          int
	appHash        string
	cancel         context.CancelFunc
	password       chan string
	attempts       int
	info           tg.SelfInfo
	sealed         []byte
	fingerprint    string
	err            error
}

func (s *server) startQR(w http.ResponseWriter, r *http.Request, u user, session string) {
	if s.qrRun == nil {
		problem(w, http.StatusConflict, "remote_required", "QR login requires the Telegram backend")
		return
	}
	var body struct {
		Label string `json:"label"`
		Owner string `json:"owner_user_id"`
		telegramAPIInput
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Label) > 128 {
		problem(w, http.StatusBadRequest, "invalid_login", "Invalid Telegram account label")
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
	s.qrMu.Lock()
	if s.qrClosed || len(s.qrLogins) >= qrLimit || s.qrWorkers >= qrLimit {
		s.qrMu.Unlock()
		problem(w, http.StatusTooManyRequests, "login_busy", "Too many active Telegram login attempts")
		return
	}
	view := qrView{ID: rand.Text(), Step: "starting", Expires: time.Now().UTC().Add(qrLifetime)}
	ctx, cancel := context.WithDeadline(context.Background(), view.Expires)
	entry := &qrLogin{view: view, session: session, label: body.Label, actor: u.ID, owner: owner,
		ownerFilter: storageOwnerFilter(r, u), appID: appID, appHash: appHash, password: make(chan string, 1), cancel: cancel}
	s.qrLogins[view.ID] = entry
	context.AfterFunc(ctx, func() {
		s.qrMu.Lock()
		delete(s.qrLogins, view.ID)
		s.qrMu.Unlock()
	})
	s.qrWorkers++
	s.qrWait.Go(func() { s.runQR(ctx, entry) })
	s.qrMu.Unlock()
	respond(w, http.StatusCreated, view)
}

func (s *server) runQR(ctx context.Context, entry *qrLogin) {
	info, raw, err := s.qrRun(ctx, entry.appID, entry.appHash, func(url string, expires time.Time) {
		expires = expires.UTC()
		s.qrMu.Lock()
		entry.view.Step, entry.view.URL, entry.view.TokenExpires = "scan", url, &expires
		s.qrMu.Unlock()
	}, func(ctx context.Context, invalid bool) (string, error) {
		s.qrMu.Lock()
		if entry.attempts >= 5 {
			s.qrMu.Unlock()
			return "", errQRPasswordLimit
		}
		entry.view.Step, entry.view.URL, entry.view.TokenExpires = "password", "", nil
		entry.view.InvalidPassword = invalid
		s.qrMu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case password := <-entry.password:
			return password, ctx.Err()
		}
	})
	defer clear(raw)
	var fingerprint string
	var sealed []byte
	if err == nil && ctx.Err() == nil {
		if info.Bot || !info.Premium {
			err = errQRIneligible
		} else {
			var normalized []byte
			normalized, fingerprint, err = gotd.ValidateUserSession(ctx, raw)
			if err == nil {
				sealed, err = s.credentials.seal(storedCredential{Session: normalized, AppID: entry.appID, AppHash: entry.appHash})
				clear(normalized)
			}
		}
	}
	s.qrMu.Lock()
	defer s.qrMu.Unlock()
	s.qrWorkers--
	if ctx.Err() != nil {
		return
	}
	entry.view.URL, entry.view.TokenExpires, entry.view.InvalidPassword = "", nil, false
	entry.info, entry.sealed, entry.fingerprint, entry.err = info, sealed, fingerprint, err
	entry.view.Step = "ready"
	if err != nil {
		entry.view.Step = "failed"
	}
}

func (s *server) qrStatus(w http.ResponseWriter, r *http.Request, u user, session string) {
	s.qrMu.Lock()
	entry := s.qrEntry(r.PathValue("id"), session, u.ID, storageOwnerFilter(r, u))
	if entry == nil {
		s.qrMu.Unlock()
		qrExpired(w)
		return
	}
	view, err := entry.view, entry.err
	s.qrMu.Unlock()
	if err != nil {
		qrProblem(w, err)
		return
	}
	if view.TokenExpires != nil && !view.TokenExpires.After(time.Now()) {
		view.URL, view.TokenExpires = "", nil
	}
	respond(w, http.StatusOK, view)
}

func (s *server) completeQR(w http.ResponseWriter, r *http.Request, u user, session string) {
	var body struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Password) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_login", "Invalid Telegram login input")
		return
	}
	id := r.PathValue("id")
	s.qrMu.Lock()
	entry := s.qrEntry(id, session, u.ID, storageOwnerFilter(r, u))
	if entry == nil {
		s.qrMu.Unlock()
		qrExpired(w)
		return
	}
	switch {
	case entry.err != nil:
		err := entry.err
		s.qrMu.Unlock()
		qrProblem(w, err)
	case entry.view.Step == "password" && body.Password != "":
		entry.attempts++
		entry.view.Step, entry.view.InvalidPassword = "verifying", false
		entry.password <- body.Password
		view := entry.view
		s.qrMu.Unlock()
		respond(w, http.StatusAccepted, view)
	case entry.view.Step == "ready" && body.Password == "":
		delete(s.qrLogins, id)
		entry.cancel()
		s.qrMu.Unlock()
		s.persistAccount(w, r, entry.owner, "user", entry.label, entry.fingerprint, entry.sealed, entry.info)
	default:
		s.qrMu.Unlock()
		problem(w, http.StatusConflict, "login_not_ready", "Telegram login is waiting for the current step")
	}
}

func (s *server) cancelQR(w http.ResponseWriter, r *http.Request, u user, session string) {
	id := r.PathValue("id")
	s.qrMu.Lock()
	entry := s.qrEntry(id, session, u.ID, storageOwnerFilter(r, u))
	if entry != nil {
		delete(s.qrLogins, id)
		entry.cancel()
	}
	s.qrMu.Unlock()
	if entry == nil {
		qrExpired(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) cancelQRSession(session string) {
	s.qrMu.Lock()
	defer s.qrMu.Unlock()
	for id, entry := range s.qrLogins {
		if entry.session == session {
			delete(s.qrLogins, id)
			entry.cancel()
		}
	}
}

func (s *server) stopQR() {
	s.qrMu.Lock()
	s.qrClosed = true
	for id, entry := range s.qrLogins {
		delete(s.qrLogins, id)
		entry.cancel()
	}
	s.qrMu.Unlock()
	s.qrWait.Wait()
}

func (s *server) qrEntry(id, session, actor string, ownerFilter int64) *qrLogin {
	entry := s.qrLogins[id]
	if entry == nil || entry.session != session || entry.actor != actor || entry.ownerFilter != ownerFilter || !entry.view.Expires.After(time.Now()) {
		return nil
	}
	return entry
}

func qrExpired(w http.ResponseWriter) {
	problem(w, http.StatusNotFound, "login_expired", "Telegram login expired")
}

func qrProblem(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errQRIneligible):
		problem(w, http.StatusBadRequest, "ineligible_account", "User sessions must have active Telegram Premium")
	case errors.Is(err, errQRPasswordLimit):
		problem(w, http.StatusBadRequest, "invalid_telegram_login", "Telegram rejected the password too many times")
	default:
		telegramProblem(w, err)
	}
}
