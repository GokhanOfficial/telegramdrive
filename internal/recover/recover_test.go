package recover

import (
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

func TestRecoverFileFlags(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		storage := fake.New(fake.Options{})
		peer := tg.Peer{ChannelID: 100}
		content := []byte("recover me")
		h := contenthash.New()
		h.Write(content)
		m := caption.Meta{Path: "/İŞ/Şırnak", User: "owner", ID: "0123456789abcdef0123456789abcdef",
			Size: int64(len(content)), Part: 1, Parts: 1, PartHash: contenthash.Hex(h.Sum()),
			Starred: true, Archived: true, Hidden: true}
		text, err := caption.Encode(m, caption.Plain, nil)
		if err != nil {
			t.Fatal(err)
		}
		id := storage.NewUploadID()
		if err := storage.SavePiece(ctx, 1, id, 0, 1, content); err != nil {
			t.Fatal(err)
		}
		msg, err := storage.SendDocument(ctx, 1, peer, id, 1, m.ID+".p01", text)
		if err != nil {
			t.Fatal(err)
		}
		result, err := Run(ctx, database, storage, 1, Options{Channels: []int64{100}, Tops: map[int64]int{100: msg.Ref.MessageID}})
		if err != nil || result.Files != 1 {
			t.Fatalf("recovery: %+v, %v", result, err)
		}
		var folds int
		if err := database.QueryRowContext(ctx, "SELECT COUNT(*) FROM nodes WHERE name_fold IN ('iş', 'şirnak')").Scan(&folds); err != nil || folds != 2 {
			t.Fatalf("recovered folded names: count %d, error %v", folds, err)
		}
		var starred, archived, hidden bool
		if err := database.QueryRowContext(ctx, database.Rebind("SELECT is_starred,is_archived,is_hidden FROM nodes WHERE uid=?"), m.ID).
			Scan(&starred, &archived, &hidden); err != nil {
			t.Fatal(err)
		}
		if !starred || !archived || !hidden {
			t.Fatalf("recovered starred=%t archived=%t hidden=%t", starred, archived, hidden)
		}
	})
}
