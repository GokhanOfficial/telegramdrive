package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	arc "github.com/GokhanOfficial/telegramdrive/internal/archive"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/plan"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func setAccountWait(t *testing.T, d time.Duration) {
	previous := accountWaitLimit
	t.Cleanup(func() { accountWaitLimit = previous })
	accountWaitLimit = d
}

func sessionsIn(t *testing.T, s *server, state string) (n int) {
	t.Helper()
	if err := s.db.QueryRowContext(t.Context(), s.db.Rebind("SELECT COUNT(*) FROM upload_sessions WHERE state = ?"), state).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The client of a whole-body upload would have to send everything again, so
// a short pause at the last step is waited out.
func TestWholeUploadWaitsOutFlood(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		s.streamOwner = "protocol:test"
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		content := []byte("sent once")
		put := func(name string) error {
			_, err := d.put(t.Context(), uploadRequest{path: []string{name}, size: int64(len(content)), mtime: time.Now().UTC()},
				struct{ io.Reader }{bytes.NewReader(content)}, func() {})
			return err
		}
		calls := func(op string) int { return storage.Stats().Calls[op] }

		storage.FailNext("SendDocument", tg.FloodWait{})
		storage.FailNext("SendDocument", tg.FloodWait{})
		if err := put("short"); err != nil {
			t.Fatalf("upload during a short pause: %v", err)
		}
		if calls("SendDocument") != 3 || calls("SavePiece") != 1 || sessionsIn(t, s, "completed") != 1 || sessionsIn(t, s, "cancelled") != 0 {
			t.Fatalf("%d posts, %d pieces, want 3 posts of the same piece", calls("SendDocument"), calls("SavePiece"))
		}

		// Either error alone ends the upload: a pause beyond the limit, and
		// a post that may have arrived and must not be repeated.
		for name, failure := range map[string]error{"long": tg.FloodWait{Seconds: 3600}, "uncertain": errors.Join(tg.ErrOutcomeUnknown, tg.FloodWait{})} {
			correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
			before, cancelled := calls("SendDocument"), sessionsIn(t, s, "cancelled")
			storage.FailNext("SendDocument", failure)
			if err := put(name); !errors.As(err, new(tg.FloodWait)) {
				t.Errorf("%s: err = %v", name, err)
			}
			if calls("SendDocument") != before+1 || sessionsIn(t, s, "cancelled") != cancelled+1 {
				t.Errorf("%s: %d posts, %d cancelled uploads", name, calls("SendDocument")-before, sessionsIn(t, s, "cancelled")-cancelled)
			}
		}
	})
}

// pauseAfterPost pauses account 1 once its first document is posted.
type pauseAfterPost struct {
	tg.Storage
	t     *testing.T
	s     *server
	until time.Time
}

func (s *pauseAfterPost) SendDocument(ctx context.Context, acct tg.AccountID, dst tg.Peer, id int64, pieces int, name, caption string) (tg.Message, error) {
	msg, err := s.Storage.SendDocument(ctx, acct, dst, id, pieces, name, caption)
	if s.until.IsZero() {
		s.until = time.Now().UTC().Add(200 * time.Millisecond)
		correctnessSQL(s.t, s.s, "UPDATE accounts SET paused_until = ?", s.until)
	}
	return msg, err
}

func (s *pauseAfterPost) SavePiece(ctx context.Context, acct tg.AccountID, id int64, no, total int, data []byte) error {
	if time.Now().Before(s.until) {
		s.t.Error("sent a piece through a paused account")
	}
	return s.Storage.SavePiece(ctx, acct, id, no, total, data)
}

func TestWholeUploadWaitsForAccountBetweenParts(t *testing.T) {
	const partSize = 2 * contenthash.SegmentSize // the smallest value of part-bytes
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		defaults := planLimits
		planLimits = func() plan.Limits {
			l := defaults()
			l.BotMaxStored, l.SplitPartStored = partSize, partSize
			return l
		}
		t.Cleanup(func() { planLimits = defaults })
		s, storage := correctnessServer(t, database)
		s.streamOwner = "protocol:test"
		correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.part-bytes',?,?)", strconv.Itoa(partSize), time.Now().UTC())
		paused := &pauseAfterPost{Storage: storage, t: t, s: s}
		s.storage = paused
		content := pipelinePayload(partSize+5, 6)
		if _, err := (protocolDrive{s: s, owner: 1, username: "owner"}).put(t.Context(), uploadRequest{path: []string{"staged.bin"}, size: int64(len(content)),
			mtime: time.Now().UTC()}, struct{ io.Reader }{bytes.NewReader(content)}, func() {}); err != nil {
			t.Fatal(err)
		}
		if got, parts := readStagedFile(t, s); !bytes.Equal(got, content) || len(parts) != 2 || paused.until.IsZero() {
			t.Fatalf("stored %d bytes in %d parts", len(got), len(parts))
		}
	})
}

func TestArchivePublishWaitsWithoutUsingAttempts(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		setAccountWait(t, 0) // leave every pause to publish
		previous := publishBackoff
		t.Cleanup(func() { publishBackoff = previous })
		publishBackoff = time.Millisecond
		s, storage := correctnessServer(t, database)
		s.streamOwner = "protocol:test"
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		publish := func(ctx context.Context, name string) (*node, error) {
			t.Helper()
			f, err := testSpool(t).stage(ctx, bytes.NewReader([]byte(name)), maxUploadSize, false, func() {})
			if err != nil {
				t.Fatal(err)
			}
			n, err := d.publish(ctx, f, 0, name, time.Time{})
			if len(s.uploadWork) != 0 && name != "busy" {
				t.Errorf("%s: %d upload slots left over", name, len(s.uploadWork))
			}
			return n, err
		}
		stored := func(name string, n *node, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if data, err := readNode(t, s, nodeID(*n)); err != nil || string(data) != name {
				t.Fatalf("%s: read %q, %v", name, data, err)
			}
		}

		for range 5 {
			storage.FailNext("SendDocument", tg.FloodWait{})
		}
		n, err := publish(t.Context(), "flood")
		stored("flood", n, err)

		until := time.Now().UTC().Add(200 * time.Millisecond)
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = ?", until)
		n, err = publish(t.Context(), "paused")
		stored("paused", n, err)
		if time.Now().Before(until) {
			t.Fatal("published through a paused account")
		}

		// Another user's uploads hold every slot until publish was refused more
		// often than it may fail.
		for range cap(s.uploadWork) {
			s.uploadWork <- struct{}{}
		}
		go func() {
			var last time.Time
			for refused := 0; refused < 5; time.Sleep(100 * time.Microsecond) {
				s.uploadSlots.Lock()
				if at := s.uploadWaiting[1]; !at.Equal(last) {
					last = at
					refused++
				}
				s.uploadSlots.Unlock()
			}
			for range cap(s.uploadWork) {
				<-s.uploadWork
			}
		}()
		n, err = publish(t.Context(), "busy")
		stored("busy", n, err)

		// Real failures still count.
		before := storage.Stats().Calls["SavePiece"]
		for range 4 {
			storage.FailNext("SavePiece", errors.New("broken"))
		}
		if _, err := publish(t.Context(), "broken"); archiveError(err) != unavailable {
			t.Fatalf("broken storage = %v", err)
		}
		if got := storage.Stats().Calls["SavePiece"] - before; got != 3 {
			t.Fatalf("%d attempts, want 3", got)
		}

		// Canceling the job ends a long pause.
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = ?", time.Now().UTC().Add(archivePublishWaitLimit/2))
		ctx, stop := context.WithCancelCause(t.Context())
		time.AfterFunc(50*time.Millisecond, func() { stop(canceled) })
		if _, err := publish(ctx, "canceled"); !errors.Is(err, canceled) {
			t.Fatalf("canceled job = %v", err)
		}
	})
}

// A pause during an extraction must not be blamed on the archive.
func TestArchiveErrorsNameTheCause(t *testing.T) {
	for _, err := range []error{errUploadBusy, errVaultPending, tg.FloodWait{Seconds: 1}, tg.ErrOutcomeUnknown} {
		if got := archiveError(err); got != unavailable {
			t.Errorf("%v became %v", err, got)
		}
	}
	if archiveError(arc.Invalid) != arc.Invalid {
		t.Error("an invalid archive lost its error")
	}
}

// Telegram limits channels as well as accounts. Asking every bot in turn
// would pause them all for the sake of one caption edit.
func TestChannelFloodPausesOneBot(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, _ := correctnessServer(t, database)
		addBot(t, s)
		addBot(t, s)
		var called []tg.AccountID
		call := func(failure error) error {
			called = nil
			return s.withChannelAccount(ctx, 1, nil, false, func(id tg.AccountID) error {
				called = append(called, id)
				if len(called) == 1 {
					return failure
				}
				return nil
			})
		}
		if err := call(tg.FloodWait{Seconds: 600}); !errors.As(err, new(tg.FloodWait)) || !slices.Equal(called, []tg.AccountID{1}) {
			t.Fatalf("called %v, %v; want only the first bot", called, err)
		}
		if !endsIn(pausedUntil(t, s, 1), 600*time.Second) || !pausedUntil(t, s, 2).IsZero() || !pausedUntil(t, s, 3).IsZero() {
			t.Fatal("want exactly the first bot paused")
		}
		// The next item goes to another bot, and other errors still fall back.
		if err := call(tg.ErrForbidden); err != nil || !slices.Equal(called, []tg.AccountID{2, 3}) {
			t.Fatalf("called %v, %v", called, err)
		}
	})
}

func TestCaptionSyncAfterFlood(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		floods, edits, stale int
	}{
		{"one bot", 1, 4, 1}, // the other bots do the rest
		{"channel", 2, 2, 4}, // the channel is limited: leave it alone
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				s, storage := correctnessServer(t, database)
				addBot(t, s)
				addBot(t, s)
				for _, name := range []string{"a", "b", "c", "d"} {
					uploadInto(t, s, 0, name, []byte(name), func() {})
				}
				correctnessSQL(t, s, "UPDATE nodes SET caption_rev = caption_rev + 1")
				for range tc.floods {
					storage.FailNext("EditCaption", tg.FloodWait{Seconds: 600})
				}
				var after jobs.RetryAfter
				if err := s.syncCaptions(t.Context(), nil); !errors.As(err, &after) || !endsIn(after.At, 600*time.Second) {
					t.Fatalf("sync = %v, want a retry after the pause", err)
				}
				var stale, paused int
				if err := s.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM file_parts p JOIN nodes n ON n.id = p.node_id
					WHERE p.caption_rev_applied < n.caption_rev), (SELECT COUNT(*) FROM accounts WHERE paused_until IS NOT NULL)`).Scan(&stale, &paused); err != nil {
					t.Fatal(err)
				}
				if edits := storage.Stats().Calls["EditCaption"]; edits != tc.edits || stale != tc.stale || paused != tc.floods {
					t.Fatalf("%d edits, %d stale captions, %d paused bots; want %+v", edits, stale, paused, tc)
				}
			})
		})
	}
}

// Archive jobs of all users run one at a time. One of them must not wait until
// midnight for a daily quota, or without end for a slot.
func TestArchivePublishGivesUpWaiting(t *testing.T) {
	previousLimit, previousBackoff := archivePublishWaitLimit, publishBackoff
	t.Cleanup(func() { archivePublishWaitLimit, publishBackoff = previousLimit, previousBackoff })
	publishBackoff = time.Millisecond
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		s.streamOwner = "protocol:test"
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		giveUp := func(name string) {
			t.Helper()
			f, err := testSpool(t).stage(t.Context(), bytes.NewReader([]byte(name)), maxUploadSize, false, func() {})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if _, err := d.publish(ctx, f, 0, name, time.Time{}); archiveError(err) != unavailable || ctx.Err() != nil {
				t.Fatalf("%s: publish = %v, %v", name, err, ctx.Err())
			}
		}

		setAccountWait(t, 0)
		archivePublishWaitLimit = 100 * time.Millisecond
		correctnessSQL(t, s, "INSERT INTO account_usage (account_id,day,bytes_uploaded,requests) VALUES (1,?,?,1)",
			time.Now().UTC().Format(time.DateOnly), accounts.DefaultBotDailyQuota)
		giveUp("quota used up until midnight")
		correctnessSQL(t, s, "DELETE FROM account_usage")
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = ?", time.Now().UTC().Add(time.Hour))
		giveUp("paused")
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
		for range cap(s.uploadWork) {
			s.uploadWork <- struct{}{}
		}
		giveUp("no slot")
		for range cap(s.uploadWork) {
			<-s.uploadWork
		}

		// Each attempt waits for the account by itself as well, and that counts:
		// without it these pauses of 50 ms would allow 20 attempts.
		setAccountWait(t, 100*time.Millisecond)
		archivePublishWaitLimit = time.Second
		for range 200 {
			storage.FailNext("SendDocument", tg.FloodWait{})
		}
		before := storage.Stats().Calls["SavePiece"]
		giveUp("flooded")
		if attempts := storage.Stats().Calls["SavePiece"] - before; attempts < 2 || attempts > 8 {
			t.Fatalf("%d attempts", attempts)
		}
	})
}

// A piece that draws a FloodWait is still in memory. Only a client that can
// resume should have to send it again.
func TestWholeUploadWaitsOutPieceFlood(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := pipelineServer(t, database)
		s.streamOwner = "protocol:test"
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		content := pipelinePayload(3*tg.PieceSize+1, 12)
		put := func(name string) error {
			_, err := d.put(t.Context(), uploadRequest{path: []string{name}, size: int64(len(content)), mtime: time.Now().UTC()},
				struct{ io.Reader }{bytes.NewReader(content)}, func() {})
			return err
		}
		floods := func(piece, count int, flood tg.FloodWait) func(context.Context, int) error {
			var seen atomic.Int32
			return func(_ context.Context, no int) error {
				if no == piece && int(seen.Add(1)) <= count {
					return flood
				}
				return nil
			}
		}

		storage.reset(floods(1, 2, tg.FloodWait{}), nil)
		if err := put("short"); err != nil {
			t.Fatalf("upload during a short pause: %v", err)
		}
		n, err := d.lookup(t.Context(), s.db, []string{"short"})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := readNode(t, s, nodeID(n)); err != nil || !bytes.Equal(got, content) || len(storage.calls) != 6 {
			t.Fatalf("stored %d bytes with %d calls, %v; want 4 pieces and 2 repeats", len(got), len(storage.calls), err)
		}
		if pausedUntil(t, s, 1).IsZero() {
			t.Fatal("other uploads were not told about the pause")
		}

		correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
		storage.reset(floods(1, 9, tg.FloodWait{Seconds: 3600}), nil)
		if err := put("long"); !errors.As(err, new(tg.FloodWait)) || !endsIn(pausedUntil(t, s, 1), time.Hour) {
			t.Fatalf("upload during a long pause: %v, paused until %v", err, pausedUntil(t, s, 1))
		}

		correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
		u := correctnessUpload(t, s, "resumable", int64(len(content)))
		p := correctnessPart(t, s, u)
		storage.reset(floods(1, 1, tg.FloodWait{}), nil)
		if err := s.storeChunk(t.Context(), u, &p, 1, "owner", 0, u.Size, bytes.NewReader(content), func() {}); !errors.As(err, new(tg.FloodWait)) {
			t.Fatalf("resumable upload = %v, want the FloodWait", err)
		}
	})
}

// A whole-body upload that failed is cancelled, so none of its workers may
// keep waiting for an account or send another piece.
func TestWholeUploadFailureStopsPieceWorkers(t *testing.T) {
	flood := tg.FloodWait{Seconds: 60} // within accountWaitLimit, far beyond waitFor
	start := func(t *testing.T, s *server, size int64, body io.Reader) (*uploadPart, func() error) {
		t.Helper()
		u := correctnessUpload(t, s, "whole", size)
		u.streamOwner = "protocol:test"
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(t.Context(), u, &p); err != nil {
			t.Fatal(err)
		}
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			err = s.streamPieces(t.Context(), u, &p, 0, size, body, func() {})
		}()
		return &p, func() error {
			t.Helper()
			waitFor(t, done, "the failed upload to stop")
			return err
		}
	}
	lastError := func(t *testing.T, s *server) (text string) {
		t.Helper()
		if err := s.db.QueryRowContext(t.Context(), "SELECT COALESCE(last_error, '') FROM accounts WHERE id = 1").Scan(&text); err != nil {
			t.Fatal(err)
		}
		return text
	}

	t.Run("producer", func(t *testing.T) {
		dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
			s, storage := pipelineServer(t, database)
			// The first segment has 16 pieces: 8 are saved, one per worker
			// draws a FloodWait and the last 4 stay queued.
			const saved = 8
			var floods sync.WaitGroup
			floods.Add(uploadPiecesInFlight)
			storage.reset(func(_ context.Context, no int) error {
				if no < saved {
					return nil
				}
				if no < saved+uploadPiecesInFlight {
					floods.Done()
				}
				return flood
			}, nil)
			pr, pw := io.Pipe()
			broken := errors.New("client went away")
			go func() {
				_, _ = pw.Write(pipelinePayload(contenthash.SegmentSize, 13))
				floods.Wait()
				_ = pw.CloseWithError(broken)
			}()
			p, wait := start(t, s, 2*contenthash.SegmentSize, pr)
			if err := wait(); !errors.Is(err, broken) {
				t.Fatalf("stream error = %v, want the body error", err)
			}
			if len(storage.calls) != saved+uploadPiecesInFlight || p.ConfirmedPieces != saved {
				t.Fatalf("pieces %v sent, %d confirmed; want no queued piece and no repeat", storage.calls, p.ConfirmedPieces)
			}
			if got := lastError(t, s); got != flood.Error() {
				t.Fatalf("last_error = %q, want only the FloodWait", got)
			}
		})
	})

	t.Run("worker", func(t *testing.T) {
		dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
			s, storage := pipelineServer(t, database)
			flooded := make(chan struct{})
			storage.reset(func(ctx context.Context, no int) error {
				switch no {
				case 0:
					close(flooded)
					return flood
				case 1:
					select {
					case <-flooded:
						return tg.ErrAuthRevoked
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			}, nil)
			_, wait := start(t, s, 3*tg.PieceSize, bytes.NewReader(pipelinePayload(3*tg.PieceSize, 14)))
			if err := wait(); !errors.Is(err, tg.ErrAuthRevoked) {
				t.Fatalf("stream error = %v, want the fatal error", err)
			}
			first := 0
			for _, no := range storage.calls {
				if no == 0 {
					first++
				}
			}
			if first != 1 {
				t.Fatalf("piece 0 was sent %d times after the upload failed", first)
			}
			if got := lastError(t, s); got != tg.ErrAuthRevoked.Error() {
				t.Fatalf("last_error = %q, want the fatal error", got)
			}
		})
	})
}

// Pieces skipped because the request ended are missing: the pipeline must not
// report success for them.
func TestPiecePipelineReportsPiecesSkippedByCancellation(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := pipelineServer(t, database)
		u := correctnessUpload(t, s, "cancelled", tg.PieceSize)
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(t.Context(), u, &p); err != nil {
			t.Fatal(err)
		}
		storage.reset(nil, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, owner := range []string{"", "protocol:test"} {
			u.streamOwner = owner
			pipe := s.startPiecePipeline(ctx, u, &p, true)
			var pending sync.WaitGroup
			pending.Add(1)
			pipe.queue <- pieceJob{data: make([]byte, tg.PieceSize), owner: &pending}
			if err := pipe.finish(); !errors.Is(err, context.Canceled) || len(storage.calls) != 0 {
				t.Fatalf("owner %q: finish = %v after %d calls, want context.Canceled without a call", owner, err, len(storage.calls))
			}
			pending.Wait()
		}
	})
}
