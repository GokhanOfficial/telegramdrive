package api

import (
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func TestMessageCountFollowsDeletedMessages(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := newMaintenanceDrive(t, database)
		correctnessSQL(t, d.server, "UPDATE channels SET active = FALSE WHERE telegram_id = 101")
		want := func(step string, n int) {
			t.Helper()
			if got := d.queryInt("SELECT message_count FROM channels WHERE telegram_id = 100"); got != n {
				t.Fatalf("%s: message_count = %d, want %d", step, got, n)
			}
		}
		drive := protocolDrive{s: d.server, owner: 1, username: "owner"}
		upload := func(name string) int64 {
			t.Helper()
			n, _, err := drive.uploadWhole(ctx, uploadRequest{name: name, size: 4, mtime: time.Now().UTC()}, strings.NewReader("data"), func() {})
			if err != nil {
				t.Fatal(err)
			}
			return nodeID(*n)
		}
		first, second := upload("first"), upload("second")
		want("two uploads", 2)

		d.trash(first)
		d.fault.setFault(failChannels(tg.ErrForbidden, 100))
		if err := d.purgeTrash(ctx, nil); err == nil {
			t.Fatal("purge of a broken channel succeeded")
		}
		want("failed purge", 2)
		d.heal()
		for range 2 {
			if err := d.purgeTrash(ctx, nil); err != nil || d.stored(first) {
				t.Fatalf("purge: %v", err)
			}
			want("purge", 1)
		}

		// The rows of finished uploads name messages the files still own.
		correctnessSQL(t, d.server, "UPDATE upload_sessions SET expires_at = ? WHERE state = 'completed'", time.Now().UTC().Add(-time.Hour))
		if err := d.expireUploads(ctx, nil); err != nil || d.queryInt("SELECT COUNT(*) FROM upload_parts") != 0 {
			t.Fatalf("expiry of finished uploads: %v", err)
		}
		want("expired finished uploads", 1)

		// One abandoned upload got as far as posting, the other did not.
		for _, posted := range []bool{true, false} {
			u := correctnessUpload(t, d.server, "abandoned", 4)
			p := correctnessPart(t, d.server, u)
			correctnessSQL(t, d.server, "UPDATE upload_parts SET account_id = 1, channel_id = 1 WHERE upload_id = ?", u.ID)
			if posted {
				p = correctnessPart(t, d.server, u)
				msg, err := d.fake.SendText(ctx, 1, tg.Peer{ChannelID: 100}, "part")
				if err != nil {
					t.Fatal(err)
				}
				if err := d.recordPostedPart(ctx, u, &p, "", msg); err != nil {
					t.Fatal(err)
				}
				want("posted part", 2)
			}
			if err := d.abortUpload(ctx, 1, u.ID); err != nil {
				t.Fatal(err)
			}
			if err := d.expireUploads(ctx, nil); err != nil || d.queryInt("SELECT COUNT(*) FROM upload_parts") != 0 {
				t.Fatalf("cleanup: %v", err)
			}
			want("cleaned up upload", 1)
		}

		correctnessSQL(t, d.server, "UPDATE channels SET message_count = 0")
		d.trash(second)
		if err := d.purgeTrash(ctx, nil); err != nil || d.stored(second) {
			t.Fatalf("purge: %v", err)
		}
		want("purge of an uncounted message", 0)
	})
}
