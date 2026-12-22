package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
)

type invite struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created_at"`
	Expires time.Time `json:"expires_at"`
	UsedBy  *string   `json:"used_by"`
	URL     string    `json:"url,omitempty"`
}

func (s *server) createInvite(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	var body struct {
		Hours int `json:"expires_in_hours"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Hours < 1 || body.Hours > 24*30 {
		problem(w, http.StatusBadRequest, "invalid_invite", "Invalid invitation expiry")
		return
	}
	var raw [32]byte
	rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	now := time.Now().UTC()
	expires := now.Add(time.Duration(body.Hours) * time.Hour)
	var id int64
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind(`INSERT INTO invites (token_hash,role,created_at,expires_at)
		VALUES (?,'user',?,?) RETURNING id`), tokenHash(token), now, expires).Scan(&id)
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusCreated, invite{ID: strconv.FormatInt(id, 10), Created: now, Expires: expires, URL: "/invite/" + token})
}

func (s *server) adminInvites(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	rows, err := s.db.QueryContext(r.Context(), `SELECT i.id,i.created_at,i.expires_at,u.username
		FROM invites i LEFT JOIN users u ON u.id=i.used_by ORDER BY i.id DESC`)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	list := make([]invite, 0)
	for rows.Next() {
		var i invite
		var id int64
		if err := rows.Scan(&id, &i.Created, &i.Expires, &i.UsedBy); err != nil {
			failed(w, r, err)
			return
		}
		i.ID = strconv.FormatInt(id, 10)
		list = append(list, i)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"invites": list})
}

func (s *server) removeInvite(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid invitation ID")
		return
	}
	if _, err := s.db.ExecContext(r.Context(), s.db.Rebind("DELETE FROM invites WHERE id = ?"), id); err != nil {
		failed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) inspectInvite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if len(token) != 64 {
		failed(w, r, sql.ErrNoRows)
		return
	}
	var expires time.Time
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind(`SELECT expires_at FROM invites
		WHERE token_hash = ? AND expires_at > ? AND used_by IS NULL`), tokenHash(token), time.Now().UTC()).Scan(&expires)
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"expires_at": expires})
}

// acceptInvite uses up an invitation. A signed-in person accepts it as they
// are. Anyone else gets an account registered at the bundled Kratos, and then
// signs in; with a central Kratos, accounts come from there. An invitation
// never grants administrator rights: those follow the identity.
func (s *server) acceptInvite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if len(token) != 64 {
		failed(w, r, sql.ErrNoRows)
		return
	}
	u, _, err := s.currentUser(r)
	if err == nil {
		id, _ := strconv.ParseInt(u.ID, 10, 64)
		err = s.db.InTx(r.Context(), func(tx *sql.Tx) error { return s.useInvite(r.Context(), tx, token, id) })
		if err != nil {
			failed(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !errors.Is(err, kratos.ErrNoSession) || s.config.Kratos.ProxyPath() == "" {
		signInProblem(w, r, err)
		return
	}
	var body struct {
		Email    string `json:"email"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	body.Email = strings.TrimSpace(body.Email)
	if !usernamePattern.MatchString(body.Username) || body.Email == "" || len(body.Email) > 320 || body.Password == "" || len(body.Password) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_user", "Enter an email address, a username and a password")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	// The identity is created before the invitation is used up. Two people
	// opening the same link must not both get one.
	s.inviteMu.Lock()
	defer s.inviteMu.Unlock()
	ctx := r.Context()
	if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id FROM invites
		WHERE token_hash = ? AND expires_at > ? AND used_by IS NULL`), tokenHash(token), time.Now().UTC()).Scan(new(int64)); err != nil {
		failed(w, r, err)
		return
	}
	identity, err := kratos.NewClient(s.config.Kratos.InternalURL).Register(ctx,
		kratos.Registration{Email: body.Email, Username: body.Username, Password: body.Password})
	if err == nil {
		// The identity exists now, so finish even if the browser went away.
		ctx = context.WithoutCancel(ctx)
		err = s.db.InTx(ctx, func(tx *sql.Tx) error {
			if err := lockUsers(ctx, s.db, tx); err != nil {
				return err
			}
			id, err := s.createIdentityUser(ctx, tx, identity)
			if err != nil {
				return err
			}
			return s.useInvite(ctx, tx, token, id)
		})
	}
	switch {
	case errors.Is(err, kratos.ErrIdentityExists):
		problem(w, http.StatusConflict, "username_conflict", "An account with this username or email already exists")
	case errors.Is(err, kratos.ErrEmailRejected):
		problem(w, http.StatusBadRequest, "invalid_email", "Enter a valid email address")
	case errors.Is(err, kratos.ErrPasswordRejected):
		problem(w, http.StatusBadRequest, "invalid_password", "Choose a stronger password")
	case errors.Is(err, kratos.ErrRegistrationRejected):
		problem(w, http.StatusBadRequest, "invalid_user", "The account could not be created")
	case errors.Is(err, kratos.ErrUnavailable):
		signInProblem(w, r, err)
	case err != nil:
		failed(w, r, err)
	default:
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *server) useInvite(ctx context.Context, tx *sql.Tx, token string, owner int64) error {
	return tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE invites SET used_by = ?
		WHERE token_hash = ? AND expires_at > ? AND used_by IS NULL RETURNING id`),
		owner, tokenHash(token), time.Now().UTC()).Scan(new(int64))
}
