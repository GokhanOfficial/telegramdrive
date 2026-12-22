package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/zeebo/blake3"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

type setting struct {
	Key     string   `json:"key"`
	Group   string   `json:"group"`
	Type    string   `json:"type"`
	Value   any      `json:"value"`
	Default any      `json:"default"`
	Locked  bool     `json:"locked"`
	Source  *string  `json:"source"`
	Options []string `json:"options,omitempty"`
	Min     int64    `json:"min,omitempty"`
	Max     int64    `json:"max,omitempty"`
	// explicit is set when the config or an admin chose the value.
	explicit bool
	// A configured default can still be overridden by an admin.
	configAsDefault bool
}

func (s *server) settingDefinitions() []setting {
	cfg := s.config.Runtime
	defs := []setting{
		{Key: "channel-max-messages", Group: "storage", Type: "int", Default: defaultChannelMaxMessages, Value: cfg.ChannelMaxMessages, Min: 1, Max: 2_000_000_000},
		{Key: "download-prefetch", Group: "downloads", Type: "int", Default: int64(2), Value: int64(cfg.DownloadPrefetch), Max: 4},
		{Key: "part-bytes", Group: "uploads", Type: "bytes", Default: int64(2000 << 20), Value: cfg.PartBytes, Min: 16 << 20, Max: 2000 << 20},
		{Key: "chunk-bytes", Group: "uploads", Type: "bytes", Default: int64(16 << 20), Value: cfg.ChunkBytes, Min: 8 << 20, Max: 64 << 20},
		{Key: "dedup-min-bytes", Group: "uploads", Type: "bytes", Default: int64(50_000_000), Value: cfg.DedupMinBytes, Max: 1 << 40},
		{Key: "upload-concurrency", Group: "uploads", Type: "int", Default: int64(3), Value: int64(cfg.UploadConcurrency), Min: 1, Max: 8},
		{Key: "folder-size-minutes", Group: "storage", Type: "int", Default: int64(60), Value: int64(cfg.FolderSizeMinutes), Max: 10080, configAsDefault: true},
		{Key: "trash-days", Group: "storage", Type: "int", Default: int64(30), Value: int64(cfg.TrashDays), Min: 1, Max: 365},
		{Key: "caption-mode", Group: "storage", Type: "enum", Default: "plain", Value: cfg.CaptionMode, Options: []string{"plain", "encrypted"}},
		{Key: "backup-hours", Group: "backup", Type: "int", Default: int64(24), Value: int64(cfg.BackupHours), Max: 168},
		{Key: "backup-keep", Group: "backup", Type: "int", Default: int64(7), Value: int64(cfg.BackupKeep), Min: 1, Max: 30},
	}
	for i := range defs {
		d := &defs[i]
		if source := s.config.Source("runtime." + d.Key); source == "" {
			d.Value = d.Default
		} else if d.configAsDefault {
			d.Default = d.Value
		} else {
			d.Locked, d.Source, d.explicit = true, &source, true
		}
	}
	return defs
}

func (d setting) parse(raw []byte) (any, error) {
	if d.Type == "enum" {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return nil, err
		}
		for _, valid := range d.Options {
			if str == valid {
				return str, nil
			}
		}
	} else {
		var n *int64
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, err
		}
		if n != nil && *n >= d.Min && *n <= d.Max && (d.Key != "chunk-bytes" || *n%(8<<20) == 0) {
			return *n, nil
		}
	}
	return nil, errors.New("value outside setting bounds")
}

func (s *server) settings(ctx context.Context) ([]setting, error) {
	return s.settingsFrom(ctx, s.db)
}

func (s *server) settingsFrom(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]setting, error) {
	defs := s.settingDefinitions()
	rows, err := q.QueryContext(ctx, "SELECT key,value_json FROM settings WHERE key LIKE 'runtime.%'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		values[key] = value
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range defs {
		d := &defs[i]
		if raw := values["runtime."+d.Key]; raw != "" && !d.Locked {
			d.Value, err = d.parse([]byte(raw))
			if err != nil {
				return nil, err
			}
			d.explicit = true
		}
	}
	return defs, nil
}

func (s *server) listSettings(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	v, err := s.settings(r.Context())
	if err != nil {
		failed(w, r, err)
		return
	}
	for i := range v {
		if v[i].Key == "upload-concurrency" && !v[i].explicit {
			// Report the automatic limit until an admin pins a value.
			auto, err := s.uploadConcurrency(r.Context(), v)
			if err != nil {
				failed(w, r, err)
				return
			}
			v[i].Value, v[i].Default = auto, auto
		}
	}
	respond(w, http.StatusOK, map[string]any{"settings": v})
}

var errVaultRequired = errors.New("encrypted captions require an encryption vault")

func (s *server) updateSettings(w http.ResponseWriter, r *http.Request, u user, key string) {
	var body struct {
		Values map[string]json.RawMessage `json:"values"`
	}
	if !decode(w, r, &body) {
		return
	}
	defs := make(map[string]setting)
	for _, d := range s.settingDefinitions() {
		defs[d.Key] = d
	}
	for name, raw := range body.Values {
		definition, ok := defs[name]
		if !ok || definition.Locked {
			problem(w, http.StatusBadRequest, "locked_setting", "Setting is unrecognized or locked")
			return
		}
		if _, err := definition.parse(raw); err != nil {
			problem(w, http.StatusBadRequest, "invalid_setting", "Invalid runtime setting value")
			return
		}
	}
	ctx := r.Context()
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		for name, raw := range body.Values {
			if name == "caption-mode" {
				var mode string
				_ = json.Unmarshal(raw, &mode)
				if mode == "encrypted" {
					var ready bool
					if err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT EXISTS (SELECT 1 FROM settings WHERE key = ? AND value_json <> 'null')"), encryptionSetting).Scan(&ready); err != nil {
						return err
					}
					if !ready {
						return errVaultRequired
					}
				}
			}
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO settings (key,value_json,updated_at)
				VALUES (?,?,?) ON CONFLICT (key) DO UPDATE SET value_json = excluded.value_json,updated_at = excluded.updated_at`),
				"runtime."+name, string(raw), time.Now().UTC()); err != nil {
				return err
			}
			if name == "caption-mode" {
				if _, err := tx.ExecContext(ctx, "UPDATE nodes SET caption_rev = caption_rev + 1 WHERE kind = 'file'"); err != nil {
					return err
				}
				if _, err := s.jobs.EnqueueTx(ctx, tx, captionJob, nil, jobs.Dedupe(captionJob)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if errors.Is(err, errVaultRequired) {
		problem(w, http.StatusConflict, "vault_required", "Configure encryption before encrypting captions")
		return
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	s.listSettings(w, r, u, key)
}

func settingValue[T any](defs []setting, key string, defaultValue T) T {
	for _, d := range defs {
		if d.Key == key {
			return d.Value.(T)
		}
	}
	return defaultValue
}

func (s *server) encodeCaption(ctx context.Context, m caption.Meta) (string, error) {
	text, _, err := s.encodeCaptionDigest(ctx, m)
	return text, err
}

// encodeCaptionDigest encodes m in the configured caption mode and returns a
// digest of the mode and metadata. Equal digests mean caption sync would post
// the same caption; encrypted captions differ byte-wise on every encoding.
func (s *server) encodeCaptionDigest(ctx context.Context, m caption.Meta) (string, []byte, error) {
	defs, err := s.settings(ctx)
	if err != nil {
		return "", nil, err
	}
	mode := settingValue(defs, "caption-mode", "plain")
	var text string
	if mode == "plain" {
		text, err = caption.EncodeStored(m, caption.Plain, nil)
	} else {
		var key tgcrypto.MasterKey
		if key, err = s.masterKey(); err == nil {
			text, err = caption.EncodeStored(m, caption.Encrypted, &key)
		}
	}
	if err != nil {
		return "", nil, err
	}
	return text, captionDigest(mode, m), nil
}

func captionDigest(mode string, m caption.Meta) []byte {
	encoded, _ := json.Marshal(struct {
		Mode string
		Meta caption.Meta
	}{mode, m})
	sum := blake3.Sum256(encoded)
	return sum[:]
}
