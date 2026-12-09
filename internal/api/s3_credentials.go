package api

import (
	"context"
	"database/sql"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/GokhanOfficial/telegramdrive/internal/s3auth"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

func s3CredentialBinding(owner int64, id string) string {
	return strconv.FormatInt(owner, 10) + ":" + id + ":"
}

func (s *server) insertS3Credential(ctx context.Context, tx *sql.Tx, owner int64, item driveCredentialInfo, secret string) error {
	key, err := loadOrCreateKey(filepath.Join(s.config.DataDir, "s3.key"))
	if err != nil {
		return err
	}
	defer clear(key[:])
	// Bind the encrypted value to its own key and user record.
	raw := []byte(s3CredentialBinding(owner, item.ID) + secret)
	defer clear(raw)
	sealed, err := session.Seal(key, raw)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO s3_credentials
		(id, user_id, label, secret_enc, created_at) VALUES (?, ?, ?, ?, ?)`),
		item.ID, owner, item.Label, sealed, item.CreatedAt)
	return err
}

func (s *server) s3Credential(ctx context.Context, id string) (s3auth.Credential, protocolDrive, bool) {
	d := protocolDrive{s: s}
	if len(id) != 32 {
		return s3auth.Credential{}, d, false
	}
	if _, err := hex.DecodeString(id); err != nil {
		return s3auth.Credential{}, d, false
	}
	var sealed []byte
	if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT u.id, u.username, k.secret_enc FROM s3_credentials k
		JOIN users u ON u.id = k.user_id WHERE k.id = ? AND u.disabled_at IS NULL`), id).Scan(&d.owner, &d.username, &sealed); err != nil {
		return s3auth.Credential{}, d, false
	}
	key, err := loadKey(filepath.Join(s.config.DataDir, "s3.key"))
	if err != nil {
		return s3auth.Credential{}, d, false
	}
	defer clear(key[:])
	raw, err := session.Open(key, sealed)
	if err != nil {
		return s3auth.Credential{}, d, false
	}
	defer clear(raw)
	secret, ok := strings.CutPrefix(string(raw), s3CredentialBinding(d.owner, id))
	return s3auth.Credential{Secret: secret, Principal: id}, d, ok && len(secret) == 64
}
