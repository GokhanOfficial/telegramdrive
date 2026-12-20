package api

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

// latencyStorage simulates MTProto upload latency with a slow tail: every
// fifth piece takes four times as long, as a congested connection would.
type latencyStorage struct {
	tg.Storage
	base time.Duration
}

func (s latencyStorage) SavePiece(ctx context.Context, _ tg.AccountID, _ int64, no, _ int, _ []byte) error {
	d := s.base
	if no%5 == 4 {
		d *= 4
	}
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// BenchmarkUploadStreamPieces streams one 16 MiB request (two segments, 32
// pieces) against latency-injected storage. Compare with the lockstep batch
// implementation by running the same benchmark on the previous revision.
func BenchmarkUploadStreamPieces(b *testing.B) {
	for _, encrypted := range []bool{false, true} {
		name := "plain"
		if encrypted {
			name = "encrypted"
		}
		b.Run(name, func(b *testing.B) {
			ctx := b.Context()
			database, err := db.Open(ctx, "sqlite", filepath.Join(b.TempDir(), "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer database.Close()
			store := accounts.NewStore(database, nil)
			s := &server{db: database, config: &config.Config{}, accounts: store, router: accounts.NewRouter(store, nil),
				jobs: jobs.New(database, nil), storage: latencyStorage{Storage: fake.New(fake.Options{}), base: 2 * time.Millisecond},
				activeParts: make(map[int64]int), uploadWork: make(chan struct{}, 3)}
			now := time.Now().UTC()
			vault := "null"
			if encrypted {
				vault = "{}"
				key, err := tgcrypto.NewMasterKey()
				if err != nil {
					b.Fatal(err)
				}
				s.crypto.RequireUnlock, s.unlockedKey = true, &key
			}
			for _, q := range []string{
				"INSERT INTO users (username,password_hash,created_at) VALUES ('owner','unused',?)",
				"INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)",
				"INSERT INTO channels (telegram_id,owner_user_id,is_vault_published,created_at) VALUES (100,1,TRUE,?)",
			} {
				if _, err := database.ExecContext(ctx, q, now); err != nil {
					b.Fatal(err)
				}
			}
			if _, err := database.ExecContext(ctx, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (1,1,TRUE)"); err != nil {
				b.Fatal(err)
			}
			if _, err := database.ExecContext(ctx, "INSERT INTO settings (key,value_json,updated_at) VALUES (?,?,?)", encryptionSetting, vault, now); err != nil {
				b.Fatal(err)
			}
			u, _, _, err := s.beginUpload(ctx, 1, uploadRequest{name: "bench", size: plainChunkSize + 1, mtime: now})
			if err != nil {
				b.Fatal(err)
			}
			parts, err := s.uploadParts(ctx, u.ID)
			if err != nil {
				b.Fatal(err)
			}
			p := parts[0]
			if _, err := s.selectUploadRoute(ctx, u, &p); err != nil {
				b.Fatal(err)
			}
			data := make([]byte, plainChunkSize)
			b.SetBytes(plainChunkSize)
			for b.Loop() {
				p.ConfirmedPieces = 0
				if err := s.streamPieces(ctx, u, &p, 0, plainChunkSize, bytes.NewReader(data), func() {}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
