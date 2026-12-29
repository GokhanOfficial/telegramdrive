package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

func TestKeyedLocks(t *testing.T) {
	var l keyedLocks
	ctx := t.Context()
	take := func(id int64, exclusive, wait bool) func() {
		t.Helper()
		release, err := l.acquire(ctx, id, exclusive, wait)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	writer := take(1, true, true)
	// 65 shared a stripe with 1 when there were 64 locks for all uploads.
	take(65, true, true)()
	if take(1, true, false) != nil || take(1, false, false) != nil {
		t.Fatal("a held lock was handed out again")
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := l.acquire(short, 1, true, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting past the deadline: %v", err)
	}
	writer()

	reader := take(1, false, true)
	other := take(1, false, true) // readers share
	waiting, giveUp := context.WithCancel(ctx)
	gone := make(chan error, 1)
	go func() {
		_, err := l.acquire(waiting, 1, true, true)
		gone <- err
	}()
	queued := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			l.mu.Lock()
			got := len(l.locks[1].waiting)
			l.mu.Unlock()
			if got == n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d waiters, want %d", got, n)
			}
		}
	}
	queued(1)
	if take(1, false, false) != nil {
		t.Fatal("a new reader overtook the waiting writer")
	}
	late := make(chan func(), 1)
	go func() {
		release, _ := l.acquire(ctx, 1, false, true)
		late <- release
	}()
	queued(2)
	giveUp() // the reader behind the writer has nothing left to wait for
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled writer: %v", err)
	}
	select {
	case release := <-late:
		release()
	case <-time.After(5 * time.Second):
		t.Fatal("reader still waits behind a writer that gave up")
	}
	reader()
	other()
	if len(l.locks) != 0 {
		t.Fatalf("%d unused locks kept", len(l.locks))
	}
}

// A job must not occupy a worker while a request holds its upload.
func TestJobsPutOffUploadInUse(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, _ := correctnessServer(t, database)
		u := correctnessUpload(t, s, "busy", 1)
		release, err := s.lockUpload(ctx, u.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		payload, _ := json.Marshal(copyPayload{u.ID, 1})
		for name, run := range map[string]jobs.Handler{"copy": s.runCopy, "finalize": s.finalizeReadyUpload} {
			done := make(chan error, 1)
			go func() { done <- run(ctx, &jobs.Job{Payload: payload}) }()
			select {
			case err := <-done:
				var after jobs.RetryAfter
				if !errors.As(err, &after) || time.Until(after.At) > 2*time.Second || time.Until(after.At) < time.Second {
					t.Errorf("%s job = %v, want a retry in 2 seconds", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s job waits for the upload lock", name)
			}
		}
	})
}

func TestOnlyResumableUploadsScheduleFinalize(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, _ := correctnessServer(t, database)
		s.streamOwner = "protocol:test"
		scheduled := func() (n int) {
			t.Helper()
			if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT COUNT(*) FROM jobs WHERE kind = ?"), finalizeUploadJob).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		if _, err := d.put(ctx, uploadRequest{path: []string{"whole"}, size: 1, mtime: time.Now().UTC()}, bytes.NewReader([]byte{1}), func() {}); err != nil {
			t.Fatal(err)
		}
		if n := scheduled(); n != 0 {
			t.Fatalf("%d finalize_upload jobs for a whole-body upload", n)
		}
		u := correctnessUpload(t, s, "resumable", 1)
		p := correctnessPart(t, s, u)
		if err := s.storeChunk(ctx, u, &p, 1, "owner", 0, 1, bytes.NewReader([]byte{1}), func() {}); err != nil {
			t.Fatal(err)
		}
		if n := scheduled(); n != 1 {
			t.Fatalf("%d finalize_upload jobs for a resumable upload, want 1", n)
		}
	})
}
