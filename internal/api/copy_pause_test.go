package api

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// senders counts the named single-part files by the account that posted them.
func senders(t *testing.T, s *server, names ...string) map[int64]int {
	t.Helper()
	count := make(map[int64]int)
	for _, name := range names {
		var account int64
		if err := s.db.QueryRowContext(t.Context(), s.db.Rebind(`SELECT p.account_id FROM file_parts p JOIN nodes n ON n.id = p.node_id
			WHERE n.name = ? ORDER BY n.id DESC LIMIT 1`), name).Scan(&account); err != nil {
			t.Fatal(err)
		}
		count[account]++
	}
	return count
}

func TestCopiesAreSharedByBots(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, _ := correctnessServer(t, database)
		addBot(t, s)
		addBot(t, s)
		correctnessSQL(t, s, "INSERT INTO nodes (uid,user_id,name,kind,created_at,modified_at) VALUES ('22222222222222222222222222222222',1,'src','dir',?,?)",
			time.Now().UTC(), time.Now().UTC())
		names := []string{"a", "b", "c", "d", "e", "f"}
		for _, name := range names {
			uploadInto(t, s, 1, name, []byte(name), func() {})
		}
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		// One request: the parts it has reserved already count.
		if _, _, err := d.copy(ctx, []string{"src"}, []string{"dst"}, false, false, false); err != nil {
			t.Fatal(err)
		}
		if got := senders(t, s, names...); got[1] != 2 || got[2] != 2 || got[3] != 2 {
			t.Fatalf("a folder of 6 files was copied by %v, want 2 each", got)
		}
		// One file per request, as sync clients do: nothing is pending between
		// them, so the bots take turns.
		var copies []string
		for i := range 6 {
			copies = append(copies, "single "+strconv.Itoa(i))
			if _, _, err := d.copy(ctx, []string{"src", "a"}, copies[i:], false, false, true); err != nil {
				t.Fatal(err)
			}
		}
		if got := senders(t, s, copies...); got[1] != 2 || got[2] != 2 || got[3] != 2 {
			t.Fatalf("6 single copies were made by %v, want 2 each", got)
		}
	})
}

// queueCopy stores content as "source" and reserves a copy of it that no
// worker has started. It returns the message of the source as well.
func queueCopy(t *testing.T, s *server, name string, content []byte) (upload, tg.MessageRef) {
	t.Helper()
	ctx := t.Context()
	source := uploadInto(t, s, 0, "source", content, func() {})
	h := contenthash.New()
	_, _ = h.Write(content)
	proof := h.Segments()[0]
	u, _, _, err := s.beginUpload(ctx, 1, uploadRequest{name: name, size: int64(len(content)), mtime: time.Now().UTC(), expected: proof[:]})
	if err != nil || u.CopySource == nil || *u.CopySource != source {
		t.Fatalf("no copy was queued: %+v, %v", u, err)
	}
	var ref tg.MessageRef
	if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT c.telegram_id, p.message_id FROM file_parts p
		JOIN channels c ON c.id = p.channel_id WHERE p.node_id = ?`), source).Scan(&ref.Channel, &ref.MessageID); err != nil {
		t.Fatal(err)
	}
	return u, ref
}

func copyJobFor(u upload) *jobs.Job {
	return &jobs.Job{Payload: []byte(`{"Upload":` + strconv.FormatInt(u.ID, 10) + `,"Owner":1}`)}
}

func TestQueuedCopyLeavesPausedBot(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		addBot(t, s)
		u, _ := queueCopy(t, s, "copy", []byte("content"))
		reserved := *correctnessPart(t, s, u).Account
		other := 3 - reserved
		hour := time.Now().UTC().Add(time.Hour)
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = ?", hour)

		// Nobody is free: wait for the reserved bot.
		var after jobs.RetryAfter
		if err := s.runCopy(ctx, copyJobFor(u)); !errors.As(err, &after) || !endsIn(after.At, time.Hour) {
			t.Fatalf("all bots paused: %v", err)
		}
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL WHERE id = ?", other)
		// A send with an unknown outcome stays where it can be looked up.
		p := correctnessPart(t, s, u)
		p.Sending = true
		var unavailable accounts.ErrNoAccount
		if _, _, err := s.selectCopyRoute(ctx, u, &p); !errors.As(err, &unavailable) || !endsIn(unavailable.RetryAt, time.Hour) {
			t.Fatalf("uncertain part: %v", err)
		}
		if got := *correctnessPart(t, s, u).Account; got != reserved {
			t.Fatalf("uncertain part moved to account %d", got)
		}
		if n := storage.Stats().Calls["CopyDocument"]; n != 0 {
			t.Fatalf("%d copies through paused bots", n)
		}

		if err := s.runCopy(ctx, copyJobFor(u)); err != nil {
			t.Fatal(err)
		}
		if got := senders(t, s, "copy"); got[other] != 1 {
			t.Fatalf("copied by %v, want the free bot %d", got, other)
		}
	})
}

// A copy that can never finish must not hold its name and quota for days.
func TestHopelessCopyIsCancelled(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		content := []byte("content")
		u, source := queueCopy(t, s, "copy", content)
		again := uploadRequest{name: "copy", size: 1, mtime: time.Now().UTC()}
		if _, _, _, err := s.beginUpload(ctx, 1, again); !errors.Is(err, errNameConflict) {
			t.Fatalf("the queued copy does not hold its name: %v", err)
		}
		if err := storage.DeleteMessages(ctx, 1, source.Channel, []int{source.MessageID}); err != nil {
			t.Fatal(err)
		}
		if err := s.runCopy(ctx, copyJobFor(u)); !errors.As(err, new(jobs.Permanent)) {
			t.Fatalf("copy of a deleted message = %v, want a permanent failure", err)
		}
		if current, err := s.uploadByID(ctx, 1, u.ID); err != nil || current.State != "cancelled" {
			t.Fatalf("session is %q, %v", current.State, err)
		}
		if _, _, _, err := s.beginUpload(ctx, 1, again); err != nil {
			t.Fatalf("the name is still taken: %v", err)
		}
	})
}

// WebDAV and S3 clients answer a 503 by repeating the COPY. The first attempt
// must not be in their way.
func TestFailedProtocolCopyCanBeRepeated(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		uploadInto(t, s, 0, "a", []byte("content"), func() {})
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		for _, s3Object := range []bool{false, true} {
			dst := []string{"copy " + strconv.FormatBool(s3Object)}
			attempt := func() error {
				_, _, err := d.copy(t.Context(), []string{"a"}, dst, false, false, s3Object)
				return err
			}
			storage.FailNext("CopyDocument", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")})
			if err := attempt(); !errors.Is(err, errCopyPending) {
				t.Fatalf("first attempt = %v", err)
			}
			if n := sessionsIn(t, s, "uploading"); n != 0 {
				t.Fatalf("%d unfinished copies left", n)
			}

			// The usual reason is a pause. While it lasts, the client has to
			// learn that waiting helps, and not that the copy is impossible.
			storage.FailNext("CopyDocument", tg.FloodWait{Seconds: 600})
			if err := attempt(); !errors.Is(err, errCopyPending) {
				t.Fatalf("flooded attempt = %v", err)
			}
			err := attempt()
			var unavailable accounts.ErrNoAccount
			if !errors.As(err, &unavailable) || !endsIn(unavailable.RetryAt, 600*time.Second) {
				t.Fatalf("attempt during the pause = %v, want ErrNoAccount until it ends", err)
			}
			w := httptest.NewRecorder()
			davError(w, httptest.NewRequest("COPY", "/", nil), err)
			if w.Code != 429 || w.Header().Get("Retry-After") == "" {
				t.Fatalf("attempt during the pause: %d %v", w.Code, w.Header())
			}
			correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
			if err := attempt(); err != nil {
				t.Fatalf("repeated copy = %v", err)
			}
		}

		// A copy that may have arrived is left to the worker, which looks for it.
		storage.FailNext("CopyDocument", tg.ErrOutcomeUnknown)
		if _, _, err := d.copy(t.Context(), []string{"a"}, []string{"uncertain"}, false, false, false); !errors.Is(err, errCopyPending) {
			t.Fatalf("uncertain copy = %v", err)
		}
		if n := sessionsIn(t, s, "uploading"); n != 1 {
			t.Fatalf("%d unfinished copies, want the uncertain one", n)
		}

		// No account at all is not a pause.
		correctnessSQL(t, s, "UPDATE accounts SET enabled = FALSE, paused_until = ?", time.Now().UTC().Add(time.Hour))
		if _, _, err := d.copy(t.Context(), []string{"a"}, []string{"impossible"}, false, false, false); !errors.Is(err, errCopyUnavailable) {
			t.Fatalf("copy without accounts = %v", err)
		}
	})
}

// A copy is posted with its final caption, like an upload.
func TestSinglePartCopySkipsCaptionSync(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		uploadInto(t, s, 0, "a", []byte("content"), func() {})
		_, n, err := protocolDrive{s: s, owner: 1, username: "owner"}.copy(t.Context(), []string{"a"}, []string{"b"}, false, false, false)
		if err != nil {
			t.Fatal(err)
		}
		finalCaption(t, s, storage, nodeID(n), "/b")
	})
}

// finalCaption checks that a new file needs no caption edit, and that caption
// sync would indeed change nothing.
func finalCaption(t *testing.T, s *server, storage tg.Storage, id int64, path string) {
	t.Helper()
	if n := pendingCaptionJobs(t, s); n != 0 {
		t.Fatalf("%d caption_sync jobs", n)
	}
	var applied, revision int64
	if err := s.db.QueryRowContext(t.Context(), s.db.Rebind(`SELECT p.caption_rev_applied, n.caption_rev FROM file_parts p
		JOIN nodes n ON n.id = p.node_id WHERE n.id = ?`), id).Scan(&applied, &revision); err != nil || applied != revision {
		t.Fatalf("caption revision %d applied of %d, %v", applied, revision, err)
	}
	posted := postedCaption(t, s, storage, id)
	if meta, err := caption.Parse(posted, nil); err != nil || meta.Path != path {
		t.Fatalf("posted caption %+v, %v", meta, err)
	}
	correctnessSQL(t, s, "UPDATE file_parts SET caption_rev_applied = 0 WHERE node_id = ?", id)
	if err := s.syncCaptions(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if synced := postedCaption(t, s, storage, id); synced != posted {
		t.Fatalf("caption sync rewrote the caption:\n%q\n%q", posted, synced)
	}
}

func TestTrashingTheTargetCancelsItsCopies(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, _ := correctnessServer(t, database)
		folder := func(name string, parent int64) int64 {
			t.Helper()
			var n node
			if err := s.db.InTx(ctx, func(tx *sql.Tx) (err error) {
				n, _, err = s.makeDirectory(ctx, tx, 1, parent, name, false)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return nodeID(n)
		}
		top := folder("top", 0)
		inner := folder("inner", top)
		elsewhere, _ := queueCopy(t, s, "elsewhere", []byte("content"))
		h := contenthash.New()
		_, _ = h.Write([]byte("content"))
		proof := h.Segments()[0]
		inside, _, _, err := s.beginUpload(ctx, 1, uploadRequest{parent: inner, name: "inside", size: 7, mtime: time.Now().UTC(), expected: proof[:]})
		if err != nil || inside.CopySource == nil {
			t.Fatalf("no copy was queued: %v", err)
		}
		plain, _, _, err := s.beginUpload(ctx, 1, uploadRequest{parent: inner, name: "plain", size: 1, mtime: time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		trash := func(id int64) (cleanups int) {
			t.Helper()
			if err := s.db.InTx(ctx, func(tx *sql.Tx) error { return s.trashTree(ctx, tx, 1, id, time.Now().UTC()) }); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT COUNT(*) FROM jobs WHERE kind = ? AND state = 'pending'"), expiredUploadJob).Scan(&cleanups); err != nil {
				t.Fatal(err)
			}
			return cleanups
		}
		if n := trash(folder("empty", 0)); n != 0 {
			t.Fatalf("%d cleanups without a copy", n)
		}
		if n := trash(top); n != 1 {
			t.Fatalf("%d cleanups, want 1", n)
		}
		for name, tc := range map[string]struct {
			u     upload
			state string
		}{"copy into the folder": {inside, "cancelled"}, "copy elsewhere": {elsewhere, "uploading"}, "resumable upload": {plain, "uploading"}} {
			if state := uploadState(t, s, tc.u); state != tc.state {
				t.Errorf("%s is %s, want %s", name, state, tc.state)
			}
		}
		if err := s.runCopy(ctx, copyJobFor(inside)); err != nil {
			t.Fatalf("job of the cancelled copy = %v", err)
		}

		// The folder of a copy can also vanish without trashTree.
		correctnessSQL(t, s, "UPDATE upload_sessions SET parent_id = ? WHERE id = ?", inner, elsewhere.ID)
		if err := s.runCopy(ctx, copyJobFor(elsewhere)); !errors.As(err, new(jobs.Permanent)) || uploadState(t, s, elsewhere) != "cancelled" {
			t.Fatalf("copy without a target = %v, session is %s", err, uploadState(t, s, elsewhere))
		}
	})
}

// The last run of a copy job cancels the session, but only if it really is the
// last one: waiting for an account is not a failed attempt.
func TestExhaustedCopyIsCancelled(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		u, _ := queueCopy(t, s, "copy", []byte("content"))
		broken := errors.New("broken")
		for _, tc := range []struct {
			name     string
			attempts int
			err      error
			state    string
		}{
			{"earlier attempt", 1, broken, "uploading"},
			{"flood on the last attempt", 2, tg.FloodWait{Seconds: 60}, "uploading"},
			{"last attempt", 2, broken, "cancelled"},
		} {
			correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
			storage.FailNext("CopyDocument", tc.err)
			job := copyJobFor(u)
			job.Attempts, job.MaxAttempts = tc.attempts, 3
			if err := s.runCopy(ctx, job); !errors.Is(err, tc.err) {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if state := uploadState(t, s, u); state != tc.state {
				t.Fatalf("%s: session is %s, want %s", tc.name, state, tc.state)
			}
		}
	})
}

// The client polls the session. It has to learn that the copy failed even after
// the session was cancelled and deleted.
func TestPollReportsCancelledCopy(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		u, _ := queueCopy(t, s, "copy", []byte("content"))
		poll := func(owner string) *httptest.ResponseRecorder {
			r := httptest.NewRequest("GET", "/", nil)
			r.SetPathValue("id", strconv.FormatInt(u.ID, 10))
			w := httptest.NewRecorder()
			s.uploadStatus(w, r, user{ID: owner}, "")
			return w
		}
		storage.FailNext("CopyDocument", errors.New("broken"))
		work, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			jobs.Run(work, s.jobs, map[string]jobs.Handler{copyJob: s.runCopy}, jobs.WorkerOpts{MaxAttempts: 1, PollInterval: 10 * time.Millisecond})
		}()
		dead := func() (n int) {
			if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE kind = 'copy_file' AND state = 'dead'").Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		for deadline := time.Now().Add(10 * time.Second); dead() == 0 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
		stop()
		<-done
		if state := uploadState(t, s, u); dead() != 1 || state != "cancelled" {
			t.Fatalf("%d dead jobs, session is %s", dead(), state)
		}
		for _, state := range []string{"cancelled", "deleted"} {
			if got := uploadState(t, s, u); got != state {
				t.Fatalf("session is %s, want %s", got, state)
			}
			if w := poll("1"); w.Code != 200 || !strings.Contains(w.Body.String(), `"error_code":"copy_failed"`) || strings.Contains(w.Body.String(), "broken") {
				t.Fatalf("%s: %d %s", state, w.Code, w.Body)
			}
			if w := poll("2"); w.Code != 404 {
				t.Fatalf("%s: another user got %d %s", state, w.Code, w.Body)
			}
			if err := s.expireUploads(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
	})
}
