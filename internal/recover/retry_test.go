package recover

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func shortRetries(t *testing.T) {
	previous := retryBackoff
	t.Cleanup(func() { retryBackoff = previous })
	retryBackoff = time.Millisecond
}

var errNetwork = &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}

// One bad moment of the network must not end a recovery that runs for hours.
func TestRecoverRetriesTransientFailures(t *testing.T) {
	shortRetries(t)
	h := newHistory()
	id := h.post(t, "/a.txt", lowUID, "content", day, false)
	h.FailNext("GetMessages", errNetwork)
	for range retryAttempts - 1 {
		h.FailNext("ReadRange", errNetwork)
	}
	files, result := h.recovered(t)
	if files["/a.txt"] != id || result != (Result{Files: 1}) || h.reads[id] != retryAttempts {
		t.Fatalf("recovered %v after %d reads; %+v", files, h.reads[id], result)
	}
}

// A file that could not be read is not a damaged one: the run has to fail
// instead of leaving the file out.
func TestRecoverGivesUpOnLastingFailure(t *testing.T) {
	shortRetries(t)
	for name, tc := range map[string]struct {
		err   error
		reads int
	}{"network": {errNetwork, retryAttempts}, "no access": {tg.ErrForbidden, 1}} {
		t.Run(name, func(t *testing.T) {
			h := newHistory()
			id := h.post(t, "/a.txt", lowUID, "content", day, false)
			for range retryAttempts + 1 {
				h.FailNext("ReadRange", tc.err)
			}
			d, err := db.Open(t.Context(), "sqlite", filepath.Join(t.TempDir(), "recovered.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			result, err := Run(t.Context(), d, h, 1, Options{Channels: []int64{100}, Tops: map[int64]int{100: h.top}})
			if !errors.Is(err, tc.err) || result.Files != 0 || h.reads[id] != tc.reads {
				t.Fatalf("%+v, %v after %d reads, want %d", result, err, h.reads[id], tc.reads)
			}
		})
	}
}

func TestRetryStopsWithItsContext(t *testing.T) {
	previous := retryBackoff
	t.Cleanup(func() { retryBackoff = previous })
	retryBackoff = time.Hour
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	calls := 0
	if err := retry(ctx, func() error { calls++; return errNetwork }); !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("retry = %v after %d calls", err, calls)
	}
}

// deletedMessages fails reads of messages deleted after the scan saw them.
type deletedMessages struct {
	*channelHistory
	gone map[int]bool
}

func (h *deletedMessages) ReadRange(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	if h.gone[ref.MessageID] {
		h.reads[ref.MessageID]++
		return nil, tg.ErrNotFound
	}
	return h.channelHistory.ReadRange(ctx, acct, ref, offset, limit)
}

func TestRecoverMessageDeletedDuringRun(t *testing.T) {
	for name, tc := range map[string]struct {
		uid  string // of the older message
		text string
		lost bool // the older message is gone as well
		want Result
	}{
		"another copy":     {highUID, "content", false, Result{Files: 1}},
		"older version":    {lowUID, "old", false, Result{Files: 1, Skipped: 1}},
		"nothing is left":  {highUID, "content", true, Result{Skipped: 1}},
		"no version works": {lowUID, "old", true, Result{Skipped: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			h := &deletedMessages{newHistory(), make(map[int]bool)}
			older := h.post(t, "/a.txt", tc.uid, tc.text, day, false)
			newer := h.post(t, "/a.txt", highUID, "content", day.Add(time.Hour), false)
			if tc.uid == highUID {
				// The earliest of equal messages speaks for the part.
				older, newer = newer, older
			}
			h.gone[newer], h.gone[older] = true, tc.lost
			d, err := db.Open(t.Context(), "sqlite", filepath.Join(t.TempDir(), "recovered.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			result, err := Run(t.Context(), d, h, 1, Options{Channels: []int64{100}, Tops: map[int64]int{100: h.top}})
			if err != nil || result != tc.want || h.reads[newer] != 1 {
				t.Fatalf("%+v, %v after %d reads of the deleted message, want %+v", result, err, h.reads[newer], tc.want)
			}
			if tc.lost {
				return
			}
			var message int
			if err := d.QueryRowContext(t.Context(), "SELECT message_id FROM file_parts").Scan(&message); err != nil || message != older {
				t.Fatalf("recovered message %d, %v, want %d", message, err, older)
			}
		})
	}
}
