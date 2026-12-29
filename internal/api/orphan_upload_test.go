package api

import (
	"bytes"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// orphanUpload creates an upload with one posted part, streamed by owner and
// last touched a while ago.
func orphanUpload(t *testing.T, s *server, name, owner string) upload {
	t.Helper()
	u, _, _, err := s.beginUpload(t.Context(), 1, uploadRequest{name: name, size: int64(len(name)), mtime: time.Now().UTC(), streamOwner: owner})
	if err != nil {
		t.Fatal(err)
	}
	p := correctnessPart(t, s, u)
	if err := s.storeChunk(t.Context(), u, &p, 1, "owner", 0, u.Size, bytes.NewReader([]byte(name)), func() {}); err != nil {
		t.Fatal(err)
	}
	correctnessSQL(t, s, "UPDATE upload_sessions SET updated_at = ? WHERE id = ?", time.Now().UTC().Add(-2*orphanGrace), u.ID)
	return u
}

func uploadState(t *testing.T, s *server, u upload) string {
	t.Helper()
	current, err := s.uploadByID(t.Context(), 1, u.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return "deleted"
	}
	if err != nil {
		t.Fatal(err)
	}
	return current.State
}

// Nobody can resume a whole-body stream whose process is gone. It must not
// hold its name, quota and posts until it expires a week later.
func TestOrphanedStreamsAreReaped(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		s.streamOwner = "protocol:now"
		kept := map[string]upload{
			"live":      orphanUpload(t, s, "live", s.streamOwner),
			"resumable": orphanUpload(t, s, "resumable", ""),
			"import":    orphanUpload(t, s, "import", "import:1"),
		}
		orphan, stuck := orphanUpload(t, s, "orphan", "protocol:crashed"), orphanUpload(t, s, "stuck", "protocol:crashed")
		if database.Dialect == db.Postgres {
			// Another server may still be about to lock its new upload, or may be
			// streaming for a long time.
			kept["starting"] = orphanUpload(t, s, "starting", "protocol:other")
			correctnessSQL(t, s, "UPDATE upload_sessions SET updated_at = ? WHERE id = ?", time.Now().UTC(), kept["starting"].ID)
			kept["streaming"] = orphanUpload(t, s, "streaming", "protocol:other")
			release, err := (&server{db: database}).lockUpload(t.Context(), kept["streaming"].ID, true)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
		}

		// The first post is deleted. The second one has to wait.
		storage.FailNext("DeleteMessages", nil)
		storage.FailNext("DeleteMessages", tg.FloodWait{Seconds: 600})
		if err := s.expireUploads(t.Context(), nil); err == nil {
			t.Fatal("the failed cleanup was not reported")
		}
		for name, u := range kept {
			if state := uploadState(t, s, u); state != "uploading" {
				t.Errorf("%s upload is %s", name, state)
			}
		}
		if state := uploadState(t, s, orphan); state != "deleted" {
			t.Errorf("orphan is %s", state)
		}
		if state := uploadState(t, s, stuck); state != "cancelled" {
			t.Errorf("orphan with a stuck post is %s: it still holds its name and quota", state)
		}
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
		if err := s.expireUploads(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if state := uploadState(t, s, stuck); state != "deleted" {
			t.Errorf("after the retry the orphan is %s", state)
		}
		var messages int
		if err := database.QueryRowContext(t.Context(), "SELECT message_count FROM channels").Scan(&messages); err != nil || messages != len(kept) {
			t.Fatalf("%d posts left, %v; want %d", messages, err, len(kept))
		}
	})
}

func TestStartupReapsOrphanedStreams(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		u, _, _, err := s.beginUpload(t.Context(), 1, uploadRequest{name: "orphan", size: 1, mtime: time.Now().UTC(), streamOwner: "protocol:crashed"})
		if err != nil {
			t.Fatal(err)
		}
		correctnessSQL(t, s, "UPDATE upload_sessions SET updated_at = ?", time.Now().UTC().Add(-2*orphanGrace))
		_, stop := New(database, &config.Config{Kratos: testKratos(), DataDir: t.TempDir(), Telegram: config.TelegramConfig{Backend: "fake"}}, nil)
		t.Cleanup(func() { _ = stop() })
		for deadline := time.Now().Add(10 * time.Second); uploadState(t, s, u) != "deleted"; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the orphan is still %s", uploadState(t, s, u))
			}
		}
	})
}
