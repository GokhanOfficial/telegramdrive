package api

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

type invite struct {
	ID      string    `json:"id"`
	Role    string    `json:"role"`
	Created time.Time `json:"created_at"`
	Expires time.Time `json:"expires_at"`
	UsedBy  *string   `json:"used_by"`
	URL     string    `json:"url,omitempty"`
}

func (s *server) createInvite(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	var body struct {
		Role  string `json:"role"`
		Hours int    `json:"expires_in_hours"`
	}
	if !decode(w, r, &body) {
		return
	}
	if (body.Role != "admin" && body.Role != "user") || body.Hours < 1 || body.Hours > 24*30 {
		problem(w, http.StatusBadRequest, "invalid_invite", "Invalid invitation role or expiry")
		return
	}
	var raw [32]byte
	rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	now := time.Now().UTC()
	expires := now.Add(time.Duration(body.Hours) * time.Hour)
	var id int64
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind(`INSERT INTO invites (token_hash,role,created_at,expires_at)
		VALUES (?,?,?,?) RETURNING id`), tokenHash(token), body.Role, now, expires).Scan(&id)
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusCreated, invite{ID: strconv.FormatInt(id, 10), Role: body.Role, Created: now, Expires: expires, URL: "/invite/" + token})
}

func (s *server) adminInvites(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	rows, err := s.db.QueryContext(r.Context(), `SELECT i.id,i.role,i.created_at,i.expires_at,u.username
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
		if err := rows.Scan(&id, &i.Role, &i.Created, &i.Expires, &i.UsedBy); err != nil {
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
	var role string
	var expires time.Time
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind(`SELECT role,expires_at FROM invites
		WHERE token_hash = ? AND expires_at > ? AND used_by IS NULL`), tokenHash(token), time.Now().UTC()).Scan(&role, &expires)
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"role": role, "expires_at": expires})
}

var errUsernameConflict = errors.New("username already exists")

func (s *server) acceptInvite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if len(token) != 64 {
		failed(w, r, sql.ErrNoRows)
		return
	}
	var c credentials
	if !decode(w, r, &c) {
		return
	}
	if !usernamePattern.MatchString(c.Username) || len(c.Password) < 12 || len(c.Password) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_credentials", "Choose a username and a password of at least 12 bytes")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	encoded := hashPassword(c.Password)
	ctx := r.Context()
	now := time.Now().UTC()
	var userID int64
	var sessionToken string
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		var invitationID int64
		var role string
		query := `SELECT id,role FROM invites WHERE token_hash = ? AND expires_at > ? AND used_by IS NULL`
		if s.db.Dialect == db.Postgres {
			query += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, s.db.Rebind(query), tokenHash(token), now).Scan(&invitationID, &role); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO users (username,password_hash,role,created_at)
			VALUES (?,?,?,?) ON CONFLICT (username) DO NOTHING RETURNING id`), c.Username, encoded, role, now).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			return errUsernameConflict
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE invites SET used_by = ? WHERE id = ?"), userID, invitationID); err != nil {
			return err
		}
		sessionToken, err = s.startSession(ctx, tx, userID, r.UserAgent())
		return err
	})
	if errors.Is(err, errUsernameConflict) {
		problem(w, http.StatusConflict, "username_conflict", "Username already exists")
		return
	}
	s.finishLogin(w, r, userID, sessionToken, http.StatusCreated, err)
}
