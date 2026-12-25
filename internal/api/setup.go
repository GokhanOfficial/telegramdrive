package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

const encryptionSetting = "setup.vault"

func (s *server) vaultStatus(ctx context.Context) (bool, bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT value_json FROM settings WHERE key = ?"), encryptionSetting).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	value = strings.TrimSpace(value)
	enabled := value != "" && value != "null" && value != `""`
	if !enabled || !s.crypto.RequireUnlock {
		return enabled, false, nil
	}
	s.setupMu.Lock()
	locked := s.unlockedKey == nil
	s.setupMu.Unlock()
	return enabled, locked, nil
}

func (s *server) setupStatus(w http.ResponseWriter, r *http.Request) {
	var administrator, encryption, account, channel bool
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind(`SELECT
		EXISTS (SELECT 1 FROM users WHERE role = 'admin' AND disabled_at IS NULL),
		EXISTS (SELECT 1 FROM settings WHERE key = ?),
		EXISTS (SELECT 1 FROM accounts WHERE enabled = TRUE AND (kind = 'bot' OR is_premium = TRUE)),
		EXISTS (SELECT 1 FROM channels c JOIN account_channels ac ON ac.channel_id = c.id
			JOIN accounts a ON a.id = ac.account_id AND a.owner_user_id = c.owner_user_id WHERE c.active = TRUE AND ac.is_admin = TRUE
			AND a.enabled = TRUE AND (a.kind = 'bot' OR a.is_premium = TRUE))`), encryptionSetting).
		Scan(&administrator, &encryption, &account, &channel)
	if err != nil {
		failed(w, r, err)
		return
	}
	var step string
	switch {
	case !administrator:
		step = "admin"
	case !encryption:
		step = "encryption"
	case !account:
		step = "accounts"
	case !channel:
		step = "channel"
	default:
		step = "done"
	}
	respond(w, http.StatusOK, map[string]string{"step": step})
}

var errEncryptionConfigured = errors.New("encryption has already been configured")

func (s *server) configureEncryption(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	var body struct {
		Passphrase *string `json:"passphrase"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Passphrase != nil && (len(*body.Passphrase) < 12 || len(*body.Passphrase) > 1024) {
		problem(w, http.StatusBadRequest, "invalid_passphrase", "Choose a passphrase between 12 and 1024 bytes")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	s.setupMu.Lock()
	defer s.setupMu.Unlock()

	ctx := r.Context()
	var exists bool
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT EXISTS (SELECT 1 FROM settings WHERE key = ?)"),
		encryptionSetting).Scan(&exists); err != nil {
		failed(w, r, err)
		return
	}
	if exists {
		problem(w, http.StatusConflict, "setup_complete", errEncryptionConfigured.Error())
		return
	}

	var encoded = "null"
	var key tgcrypto.MasterKey
	if body.Passphrase != nil {
		var err error
		if s.crypto.RequireUnlock {
			key, err = tgcrypto.NewMasterKey()
		} else {
			key, err = loadOrCreateKey(s.crypto.KeyFile)
		}
		if err != nil {
			failed(w, r, err)
			return
		}
		vault, err := tgcrypto.WrapMasterKey(key, *body.Passphrase, tgcrypto.DefaultKDFParams())
		if err != nil {
			failed(w, r, err)
			return
		}
		// Vault encodings contain only the fixed prefix and base64 data.
		encoded = strconv.Quote(vault.Encode())
	}

	var inserted string
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO settings (key, value_json, updated_at)
		VALUES (?, ?, ?) ON CONFLICT (key) DO NOTHING RETURNING key`),
		encryptionSetting, encoded, time.Now().UTC()).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		problem(w, http.StatusConflict, "setup_complete", errEncryptionConfigured.Error())
		return
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	if body.Passphrase != nil && s.crypto.RequireUnlock {
		s.unlockedKey = &key
	}
	s.setupStatus(w, r)
}

func loadKey(path string) (tgcrypto.MasterKey, error) {
	var key tgcrypto.MasterKey
	file, err := os.Open(path)
	if err != nil {
		return key, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return key, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != int64(len(key)) {
		return key, errors.New("invalid master key file size or permissions")
	}
	_, err = io.ReadFull(file, key[:])
	return key, err
}

func loadOrCreateKey(path string) (tgcrypto.MasterKey, error) {
	key, err := loadKey(path)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	key, err = tgcrypto.NewMasterKey()
	if err != nil {
		return key, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return key, err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".master-key-*")
	if err != nil {
		return key, err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(key[:])
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return key, err
	}
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return key, err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return key, err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return key, err
	}
	return loadKey(path)
}

var errKeyLocked = errors.New("master key locked")

func (s *server) masterKey() (tgcrypto.MasterKey, error) {
	if !s.crypto.RequireUnlock {
		return loadKey(s.crypto.KeyFile)
	}
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.unlockedKey == nil {
		return tgcrypto.MasterKey{}, errKeyLocked
	}
	return *s.unlockedKey, nil
}

func (s *server) unlock(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	var body struct {
		Passphrase string `json:"passphrase"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Passphrase) == 0 || len(body.Passphrase) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_passphrase", "Invalid passphrase")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	var encoded string
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind("SELECT value_json FROM settings WHERE key = ?"), encryptionSetting).Scan(&encoded)
	if err != nil {
		failed(w, r, err)
		return
	}
	var payload string
	if json.Unmarshal([]byte(encoded), &payload) != nil || payload == "" {
		problem(w, http.StatusConflict, "encryption_disabled", "Encryption is disabled")
		return
	}
	vault, err := tgcrypto.DecodeVaultBlob(payload)
	if err != nil {
		failed(w, r, err)
		return
	}
	key, err := tgcrypto.UnwrapMasterKey(vault, body.Passphrase)
	if err != nil {
		problem(w, http.StatusForbidden, "invalid_passphrase", "Incorrect passphrase")
		return
	}
	s.setupMu.Lock()
	s.unlockedKey = &key
	s.setupMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// keyProtection tells the administrator whether the raw master key lies on this
// server's disk. A file left behind after switching to require-unlock counts.
func (s *server) keyProtection(w http.ResponseWriter, _ *http.Request, _ user, _ string) {
	_, err := os.Lstat(s.crypto.KeyFile)
	respond(w, http.StatusOK, map[string]bool{
		"require_unlock":   s.crypto.RequireUnlock,
		"key_file_present": !errors.Is(err, os.ErrNotExist),
	})
}

func (s *server) rewrapVault(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	var body struct {
		Current string `json:"current_passphrase"`
		Next    string `json:"new_passphrase"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Current) == 0 || len(body.Current) > 1024 || len(body.Next) < 12 || len(body.Next) > 1024 {
		problem(w, http.StatusBadRequest, "invalid_passphrase", "Choose a passphrase between 12 and 1024 bytes")
		return
	}
	if !s.limitPasswords(w, r) {
		return
	}
	defer func() { <-s.passwordWork }()
	s.vaultMu.Lock()
	defer s.vaultMu.Unlock()
	ctx := r.Context()
	var encoded string
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT value_json FROM settings WHERE key = ?"), encryptionSetting).Scan(&encoded); err != nil {
		failed(w, r, err)
		return
	}
	var text *string
	if json.Unmarshal([]byte(encoded), &text) != nil || text == nil {
		problem(w, http.StatusConflict, "encryption_disabled", "Encryption is disabled")
		return
	}
	vault, err := tgcrypto.DecodeVaultBlob(*text)
	if err != nil {
		failed(w, r, err)
		return
	}
	key, err := tgcrypto.UnwrapMasterKey(vault, body.Current)
	if err != nil {
		problem(w, http.StatusForbidden, "invalid_passphrase", "Incorrect passphrase")
		return
	}
	wrapped, err := tgcrypto.WrapMasterKey(key, body.Next, tgcrypto.DefaultKDFParams())
	if err != nil {
		failed(w, r, err)
		return
	}
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE settings SET value_json = ?, updated_at = ? WHERE key = ?"),
			strconv.Quote(wrapped.Encode()), time.Now().UTC(), encryptionSetting); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE channels SET is_vault_published = FALSE"); err != nil {
			return err
		}
		_, err := s.jobs.EnqueueTx(ctx, tx, vaultPublishJob, nil, jobs.Dedupe(vaultPublishJob))
		return err
	})
	if err != nil {
		failed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
