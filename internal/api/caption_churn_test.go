package api

import (
	"bytes"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func pendingCaptionJobs(t *testing.T, s *server) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), s.db.Rebind("SELECT COUNT(*) FROM jobs WHERE kind = ? AND state = 'pending'"), captionJob).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func postedCaption(t *testing.T, s *server, storage tg.Storage, node int64) string {
	t.Helper()
	var channel, message int64
	if err := s.db.QueryRowContext(t.Context(), s.db.Rebind(`SELECT c.telegram_id, p.message_id FROM file_parts p
		JOIN channels c ON c.id = p.channel_id WHERE p.node_id = ?`), node).Scan(&channel, &message); err != nil {
		t.Fatal(err)
	}
	messages, err := storage.GetMessages(t.Context(), 1, channel, []int{int(message)})
	if err != nil || len(messages) != 1 {
		t.Fatalf("read posted part: %v", err)
	}
	return messages[0].Caption
}

// uploadInto uploads content as one part under parent, running hook between
// posting the part and finalizing the node.
func uploadInto(t *testing.T, s *server, parent int64, name string, content []byte, hook func()) int64 {
	t.Helper()
	ctx := t.Context()
	u, _, _, err := s.beginUpload(ctx, 1, uploadRequest{parent: parent, name: name, size: int64(len(content)), mtime: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	p := correctnessPart(t, s, u)
	if err := s.storeChunk(ctx, u, &p, 1, "owner", 0, u.Size, bytes.NewReader(content), func() {}); err != nil {
		t.Fatal(err)
	}
	hook()
	n, err := s.finishUpload(ctx, u)
	if err != nil || n == nil {
		t.Fatalf("finish: %v", err)
	}
	return nodeID(*n)
}

// A single-part upload posts its final caption with sendMedia, so finishing
// it schedules no caption_sync job and leaves nothing dirty.
func TestSinglePartUploadSkipsCaptionSync(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		correctnessSQL(t, s, "INSERT INTO nodes (uid,user_id,name,kind,created_at,modified_at) VALUES ('22222222222222222222222222222222',1,'docs','dir',?,?)",
			time.Now().UTC(), time.Now().UTC())
		node := uploadInto(t, s, 1, "report.txt", []byte("final caption"), func() {})
		if got := pendingCaptionJobs(t, s); got != 0 {
			t.Fatalf("%d caption_sync jobs after a single-part upload", got)
		}
		if dirty, err := s.captionsDirty(ctx); err != nil || dirty {
			t.Fatalf("captions dirty = %v, %v", dirty, err)
		}
		posted := postedCaption(t, s, storage, node)
		meta, err := caption.Parse(posted, nil)
		var hash string
		if err == nil {
			err = s.db.QueryRowContext(ctx, s.db.Rebind("SELECT content_hash FROM nodes WHERE id = ?"), node).Scan(&hash)
		}
		if err != nil || meta.ContentHash == "" || meta.ContentHash != hash || meta.Path != "/docs/report.txt" {
			t.Fatalf("posted caption %+v (node hash %q): %v", meta, hash, err)
		}
		// Caption sync, forced to run, writes exactly the caption already posted.
		correctnessSQL(t, s, "UPDATE file_parts SET caption_rev_applied = 0")
		if err := s.syncCaptions(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if synced := postedCaption(t, s, storage, node); synced != posted {
			t.Fatalf("caption sync rewrote the caption:\n%q\n%q", posted, synced)
		}
	})
}

// A rename between posting and finalizing makes the posted path stale: the
// upload must leave the edit to caption_sync.
func TestRenameDuringUploadKeepsCaptionSync(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		correctnessSQL(t, s, "INSERT INTO nodes (uid,user_id,name,kind,created_at,modified_at) VALUES ('22222222222222222222222222222222',1,'docs','dir',?,?)",
			time.Now().UTC(), time.Now().UTC())
		node := uploadInto(t, s, 1, "report.txt", []byte("stale path"), func() {
			correctnessSQL(t, s, "UPDATE nodes SET name = 'renamed', name_fold = 'renamed' WHERE id = 1")
		})
		if got := pendingCaptionJobs(t, s); got != 1 {
			t.Fatalf("%d caption_sync jobs after a rename during upload", got)
		}
		if err := s.syncCaptions(ctx, nil); err != nil {
			t.Fatal(err)
		}
		meta, err := caption.Parse(postedCaption(t, s, storage, node), nil)
		if err != nil || meta.Path != "/renamed/report.txt" {
			t.Fatalf("synced caption %+v: %v", meta, err)
		}
	})
}

func TestMaintenanceSchedulesCaptionSyncOnlyWhenDirty(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		uploadInto(t, s, 0, "clean.txt", []byte("clean"), func() {})
		if dirty, err := s.captionsDirty(t.Context()); err != nil || dirty {
			t.Fatalf("clean drive reported dirty captions: %v %v", dirty, err)
		}
		correctnessSQL(t, s, "UPDATE nodes SET caption_rev = caption_rev + 1 WHERE kind = 'file'")
		if dirty, err := s.captionsDirty(t.Context()); err != nil || !dirty {
			t.Fatalf("starred file not reported dirty: %v %v", dirty, err)
		}
	})
}
