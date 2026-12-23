package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/recover"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// An old version restored after a newer one was trashed is the live file.
// Recovery only sees captions, so the restore must reach Telegram.
func TestRecoverRestoredVersion(t *testing.T) {
	const passphrase = "test-passphrase"
	for name, c := range map[string]struct {
		mode     string
		revision int
	}{
		"plain": {"plain", 1}, "plain after an earlier recovery": {"plain", 0}, "encrypted": {"encrypted", 1},
	} {
		t.Run(name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				s, storage := correctnessServer(t, database)
				correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.caption-mode',?,?)", fmt.Sprintf("%q", c.mode), time.Now().UTC())
				key, err := tgcrypto.NewMasterKey()
				if err != nil {
					t.Fatal(err)
				}
				s.crypto.RequireUnlock, s.unlockedKey = true, &key
				vault, err := tgcrypto.WrapMasterKey(key, passphrase, tgcrypto.KDFParams{Time: 1, MemoryKiB: 8 << 10, Threads: 1})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := storage.SendText(ctx, 1, tg.Peer{ChannelID: 100}, vault.Encode()); err != nil {
					t.Fatal(err)
				}
				folder := func(uid string) int64 {
					var id int64
					now := time.Now().UTC()
					if err := database.QueryRowContext(ctx, database.Rebind(`INSERT INTO nodes (uid,user_id,name,name_fold,kind,created_at,modified_at)
						VALUES (?,1,'docs','docs','dir',?,?) RETURNING id`), uid, now, now).Scan(&id); err != nil {
						t.Fatal(err)
					}
					return id
				}
				post := func(handler func(http.ResponseWriter, *http.Request, user, string), id int64) {
					t.Helper()
					w := httptest.NewRecorder()
					handler(w, httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"ids":["%d"]}`, id))), user{ID: "1"}, "")
					if w.Code >= 300 {
						t.Fatal(w.Code, w.Body.String())
					}
				}

				oldDocs := folder(strings.Repeat("a", 32))
				old := uploadInto(t, s, oldDocs, "a.txt", []byte("old version"), func() {})
				correctnessSQL(t, s, "UPDATE nodes SET caption_rev = ? WHERE id = ?", c.revision, old)
				correctnessSQL(t, s, "UPDATE file_parts SET caption_rev_applied = ? WHERE node_id = ?", c.revision, old)
				post(s.trashNodes, oldDocs)
				newDocs := folder(strings.Repeat("b", 32))
				uploadInto(t, s, newDocs, "a.txt", []byte("newer version"), func() {})
				post(s.trashNodes, newDocs)
				if dirty, err := s.captionsDirty(ctx); err != nil || dirty {
					t.Fatalf("trashing scheduled caption edits: %v, %v", dirty, err)
				}
				before := postedCaption(t, s, storage, old)
				time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second))) // Telegram dates have whole seconds.
				post(s.restoreNodes, oldDocs)
				if err := s.syncCaptions(ctx, nil); err != nil {
					t.Fatal(err)
				}
				// Telegram ignores an edit to the same text, so compare it as well:
				// recovery alone could pick the right version by a lucky UID.
				if postedCaption(t, s, storage, old) == before {
					t.Fatal("restoring did not change the posted caption")
				}

				target, err := db.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "recovered.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer target.Close()
				result, err := recover.Run(ctx, target, storage, 1, recover.Options{Channels: []int64{100}, Passphrase: passphrase})
				if err != nil || result != (recover.Result{Files: 1, Superseded: 1}) {
					t.Fatalf("recovery: %+v, %v", result, err)
				}
				var want, got string
				if err := database.QueryRowContext(ctx, database.Rebind("SELECT uid FROM nodes WHERE id = ?"), old).Scan(&want); err != nil {
					t.Fatal(err)
				}
				if err := target.QueryRowContext(ctx, `SELECT f.uid FROM nodes f JOIN nodes d ON d.id = f.parent_id
					WHERE d.name = 'docs' AND f.name = 'a.txt'`).Scan(&got); err != nil || got != want {
					t.Fatalf("recovered version %q, want %q: %v", got, want, err)
				}
			})
		})
	}
}
