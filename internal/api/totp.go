package api

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

var errTOTP = errors.New("invalid TOTP code")

// matchTOTP checks the current 30-second window and the adjacent windows
// for clock skew, accepting a newer time step only.
func matchTOTP(secret []byte, code string, now time.Time, last *int64) (int64, bool) {
	if len(code) != 6 {
		return 0, false
	}
	step := now.Unix() / 30
	var match int64
	for candidate := step - 1; candidate <= step+1; candidate++ {
		var counter [8]byte
		binary.BigEndian.PutUint64(counter[:], uint64(candidate))
		h := hmac.New(sha1.New, secret)
		_, _ = h.Write(counter[:])
		digest := h.Sum(nil)
		offset := int(digest[len(digest)-1] & 15)
		n := (binary.BigEndian.Uint32(digest[offset:]) & 0x7fffffff) % 1_000_000
		if subtle.ConstantTimeCompare([]byte(fmt.Sprintf("%06d", n)), []byte(code)) == 1 && (last == nil || candidate > *last) {
			match = candidate
		}
	}
	return match, match != 0
}

func (s *server) updateTOTP(w http.ResponseWriter, r *http.Request, u user, sessionKey string) {
	var body struct {
		Password    string  `json:"password"`
		Code        string  `json:"code"`
		Secret      *string `json:"secret"`
		CurrentCode string  `json:"current_code"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Password) > 1024 || !s.limitPasswords(w, r) {
		if len(body.Password) > 1024 {
			problem(w, http.StatusBadRequest, "invalid_password", "Invalid password")
		}
		return
	}
	defer func() { <-s.passwordWork }()
	id, _ := strconv.ParseInt(u.ID, 10, 64)
	ctx := r.Context()
	var password string
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT password_hash FROM users WHERE id = ?"), id).Scan(&password); err != nil {
		failed(w, r, err)
		return
	}
	if !matchesPassword(body.Password, password) {
		problem(w, http.StatusForbidden, "invalid_credentials", "Invalid credentials")
		return
	}
	var newSecret []byte
	if body.Secret != nil {
		var err error
		newSecret, err = base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(*body.Secret))
		if err != nil || len(newSecret) < 20 || len(newSecret) > 64 {
			problem(w, http.StatusBadRequest, "invalid_totp_secret", "Supply a base32-encoded secret of 20 to 64 bytes")
			return
		}
		defer clear(newSecret)
	}
	key, err := loadOrCreateKey(s.totpKeyFile)
	if err != nil {
		failed(w, r, err)
		return
	}
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		var previous []byte
		var last *int64
		q := "SELECT totp_secret_enc,totp_last_step FROM users WHERE id = ? AND password_hash = ? AND disabled_at IS NULL"
		if s.db.Dialect == db.Postgres {
			q += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, s.db.Rebind(q), id, password).Scan(&previous, &last); err != nil {
			return err
		}
		now := time.Now().UTC()
		if len(previous) != 0 {
			secret, err := session.Open(key, previous)
			if err != nil {
				return err
			}
			_, ok := matchTOTP(secret, body.CurrentCode, now, last)
			clear(secret)
			if !ok {
				return errTOTP
			}
		}
		var sealed []byte
		var step *int64
		if body.Secret != nil {
			next, ok := matchTOTP(newSecret, body.Code, now, nil)
			if !ok {
				return errTOTP
			}
			step = &next
			var err error
			sealed, err = session.Seal(key, newSecret)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE users SET totp_secret_enc = ?, totp_last_step = ? WHERE id = ?"), sealed, step, id); err != nil {
			return err
		}
		if err := s.revokeDriveCredentials(ctx, tx, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?"), id, sessionKey)
		return err
	})
	if err == errTOTP {
		problem(w, http.StatusForbidden, "invalid_totp", "Invalid or already used authentication code")
		return
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
