package api

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const appPasswordLimit = 32

type driveCredential string

const (
	webDAVPassword driveCredential = "application_passwords"
	s3AccessKey    driveCredential = "s3_credentials"
)

// credentialRoutes uses only the two internal credential table constants.
func (s *server) credentialRoutes(mux *http.ServeMux, path string, kind driveCredential) {
	mux.HandleFunc("GET "+path, s.authenticated(func(w http.ResponseWriter, r *http.Request, u user, _ string) {
		s.listDriveCredentials(w, r, u, kind)
	}))
	mux.HandleFunc("POST "+path, s.authenticated(s.recentlySignedIn(func(w http.ResponseWriter, r *http.Request, u user, _ string) {
		s.createDriveCredential(w, r, u, kind)
	})))
	mux.HandleFunc("DELETE "+path+"/{id}", s.authenticated(func(w http.ResponseWriter, r *http.Request, u user, _ string) {
		s.revokeDriveCredential(w, r, u, kind)
	}))
}

var errAppPasswordLimit = errors.New("application password limit reached")

type driveCredentialInfo struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *server) listDriveCredentials(w http.ResponseWriter, r *http.Request, u user, kind driveCredential) {
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	rows, err := s.db.QueryContext(r.Context(), s.db.Rebind(`SELECT id, label, created_at
		FROM `+string(kind)+` WHERE user_id = ? ORDER BY created_at, id`), owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]driveCredentialInfo, 0)
	for rows.Next() {
		var item driveCredentialInfo
		if err := rows.Scan(&item.ID, &item.Label, &item.CreatedAt); err != nil {
			failed(w, r, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) createDriveCredential(w http.ResponseWriter, r *http.Request, u user, kind driveCredential) {
	var body struct {
		Label string `json:"label"`
	}
	if !decode(w, r, &body) {
		return
	}
	body.Label = strings.TrimSpace(body.Label)
	if body.Label == "" || len(body.Label) > 128 || !utf8.ValidString(body.Label) ||
		strings.ContainsAny(body.Label, "\x00\r\n") {
		problem(w, http.StatusBadRequest, "invalid_request", "Invalid label")
		return
	}
	ctx := r.Context()
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	item := driveCredentialInfo{ID: hex.EncodeToString(randBytes(16)), Label: body.Label, CreatedAt: time.Now().UTC()}
	secret := hex.EncodeToString(randBytes(32))
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		// The account may have been disabled since the request was admitted.
		if err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT id FROM users WHERE id = ? AND disabled_at IS NULL"), owner).Scan(new(int64)); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT COUNT(*) FROM "+string(kind)+" WHERE user_id = ?"), owner).Scan(&count); err != nil {
			return err
		}
		if count >= appPasswordLimit {
			return errAppPasswordLimit
		}
		if kind == s3AccessKey {
			return s.insertS3Credential(ctx, tx, owner, item, secret)
		}
		_, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO application_passwords
			(id, user_id, label, secret_hash, created_at) VALUES (?, ?, ?, ?, ?)`),
			item.ID, owner, item.Label, tokenHash(secret), item.CreatedAt)
		return err
	})
	switch {
	case errors.Is(err, errAppPasswordLimit):
		message := "Revoke an application password before creating another"
		if kind == s3AccessKey {
			message = "Revoke an S3 credential before creating another"
		}
		problem(w, http.StatusConflict, "credential_limit", message)
	case errors.Is(err, sql.ErrNoRows):
		problem(w, http.StatusUnauthorized, "unauthenticated", "Sign in required")
	case err != nil:
		failed(w, r, err)
	case kind == s3AccessKey:
		respond(w, http.StatusCreated, struct {
			driveCredentialInfo
			Secret string `json:"secret_access_key"`
		}{item, secret})
	default:
		respond(w, http.StatusCreated, struct {
			driveCredentialInfo
			Password string `json:"password"`
		}{item, secret})
	}
}

func (s *server) revokeDriveCredential(w http.ResponseWriter, r *http.Request, u user, kind driveCredential) {
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	var id string
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind(`DELETE FROM `+string(kind)+`
		WHERE user_id = ? AND id = ? RETURNING id`), owner, r.PathValue("id")).Scan(&id)
	if err != nil {
		failed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) applicationUser(ctx context.Context, username, secret string) (protocolDrive, error) {
	drive := protocolDrive{s: s, username: username}
	if !usernamePattern.MatchString(username) || len(secret) != 64 {
		return drive, sql.ErrNoRows
	}
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT u.id FROM users u
		JOIN application_passwords p ON u.id = p.user_id
		WHERE p.secret_hash = ? AND u.username = ? AND u.disabled_at IS NULL`),
		tokenHash(secret), username).Scan(&drive.owner)
	return drive, err
}

// revokeDriveCredentials is part of the same transaction as disabling a user,
// so issuance cannot race with that change.
func (s *server) revokeDriveCredentials(ctx context.Context, tx *sql.Tx, owner int64) error {
	for _, kind := range []driveCredential{webDAVPassword, s3AccessKey} {
		if _, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM "+string(kind)+" WHERE user_id = ?"), owner); err != nil {
			return err
		}
	}
	return nil
}
