package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/plan"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func stageBytes(t *testing.T, spool *uploadSpool, data []byte) *stagedUpload {
	t.Helper()
	f, err := spool.stage(t.Context(), bytes.NewReader(data), maxUploadSize, false, func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.release)
	return f
}

func testSpool(t *testing.T) *uploadSpool {
	return &uploadSpool{config: config.SpoolConfig{Enabled: true, Dir: t.TempDir(), MaxBytes: 64 << 20}}
}

func TestStagedSections(t *testing.T) {
	data := pipelinePayload(3*spoolBuffer+77, 1)
	spool := testSpool(t)
	var parts s3StagedParts
	for _, piece := range [][]byte{data[:spoolBuffer+5], nil, data[spoolBuffer+5 : spoolBuffer+6], data[spoolBuffer+6:]} {
		parts = append(parts, s3StagedPart{stagedUpload: stageBytes(t, spool, piece)})
	}
	whole, size := stageBytes(t, spool, data), int64(len(data))
	for _, r := range [][2]int64{{0, size}, {1, 15}, {16, 16}, {17, 40}, {spoolBuffer - 3, 20}, {spoolBuffer + 5, 1}, {spoolBuffer + 6, 9}, {size - 1, 1}, {size, 0}} {
		want := data[r[0] : r[0]+r[1]]
		for name, body := range map[string]stagedBody{"one file": whole, "several parts": parts} {
			if got, err := io.ReadAll(body.section(r[0], r[1])); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s [%d,+%d): %d bytes, %v", name, r[0], r[1], len(got), err)
			}
		}
	}
}

// accountStorage calls hook with the account of every piece before saving it.
type accountStorage struct {
	tg.Storage
	hook func(context.Context, tg.AccountID) error
}

func (s *accountStorage) SavePiece(ctx context.Context, account tg.AccountID, file int64, no, total int, data []byte) error {
	if err := s.hook(ctx, account); err != nil {
		return err
	}
	return s.Storage.SavePiece(ctx, account, file, no, total, data)
}

// stagedServer has the given number of bots and splits files from 16 MiB
// into parts of at least one segment.
func stagedServer(t *testing.T, database *db.DB, bots int, hook func(context.Context, tg.AccountID) error) *server {
	t.Helper()
	defaults := planLimits
	planLimits = func() plan.Limits {
		l := defaults()
		l.ParallelMinSize, l.ParallelPartMin = 2*contenthash.SegmentSize, contenthash.SegmentSize
		return l
	}
	t.Cleanup(func() { planLimits = defaults })
	s, storage := correctnessServer(t, database)
	s.storage = &accountStorage{Storage: storage, hook: hook}
	s.uploadWork = make(chan struct{}, 8)
	for id := 2; id <= bots; id++ {
		correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", time.Now().UTC())
		correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (?,1,TRUE)", id)
	}
	return s
}

func putStaged(t *testing.T, s *server, data []byte) error {
	t.Helper()
	d := protocolDrive{s: s, owner: 1, username: "owner"}
	_, err := d.put(t.Context(), uploadRequest{path: []string{"staged.bin"}, size: int64(len(data)), mtime: time.Now().UTC(),
		staged: stageBytes(t, testSpool(t), data)}, nil, func() {})
	if len(s.uploadWork) != 0 || len(s.uploadUsers) != 0 || len(s.activeParts) != 0 {
		t.Errorf("slots left over: %d, %v, %v", len(s.uploadWork), s.uploadUsers, s.activeParts)
	}
	return err
}

func readStagedFile(t *testing.T, s *server) ([]byte, []downloadPart) {
	t.Helper()
	n, err := protocolDrive{s: s, owner: 1}.lookup(t.Context(), s.db, []string{"staged.bin"})
	if err != nil {
		t.Fatal(err)
	}
	_, r, err := s.openDownload(t.Context(), 1, nodeID(n))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data, r.parts
}

func TestStagedUploadSendsPartsThroughSeveralBots(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		data := pipelinePayload(3*contenthash.SegmentSize, 2)
		// Hold every piece until each of the three bots sends one.
		var mu sync.Mutex
		seen, all := make(map[tg.AccountID]bool), make(chan struct{})
		s := stagedServer(t, database, 3, func(ctx context.Context, id tg.AccountID) error {
			mu.Lock()
			if !seen[id] {
				seen[id] = true
				if len(seen) == 3 {
					close(all)
				}
			}
			mu.Unlock()
			select {
			case <-all:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return errors.New("the bots did not send at the same time")
			}
		})
		// The bots start with unequal quotas left; that must not double them up.
		correctnessSQL(t, s, "INSERT INTO account_usage (account_id,day,bytes_uploaded,requests) VALUES (1,?,100000000000,1)",
			time.Now().UTC().Format(time.DateOnly))
		if err := putStaged(t, s, data); err != nil {
			t.Fatal(err)
		}
		got, parts := readStagedFile(t, s)
		if !bytes.Equal(got, data) || len(parts) != 3 {
			t.Fatalf("stored %d bytes in %d parts", len(got), len(parts))
		}
		senders := make(map[int64]bool)
		for _, p := range parts {
			senders[*p.account] = true
		}
		if len(senders) != 3 {
			t.Fatalf("parts were sent by %v", senders)
		}
	})
}

// A part that finds every account full waits for a worker whose part ends
// instead of failing the upload.
func TestStagedUploadWaitsForAnAccount(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		data := pipelinePayload(3*contenthash.SegmentSize, 3)
		s := stagedServer(t, database, 3, func(context.Context, tg.AccountID) error { return nil })
		correctnessSQL(t, s, "UPDATE accounts SET max_concurrent_parts = 1")
		s.activeParts[2], s.activeParts[3] = 1, 1 // busy with other uploads
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		if _, err := d.put(t.Context(), uploadRequest{path: []string{"staged.bin"}, size: int64(len(data)), mtime: time.Now().UTC(),
			staged: stageBytes(t, testSpool(t), data)}, nil, func() {}); err != nil {
			t.Fatal(err)
		}
		got, parts := readStagedFile(t, s)
		if !bytes.Equal(got, data) || len(parts) != 3 {
			t.Fatalf("stored %d bytes in %d parts", len(got), len(parts))
		}
		for _, p := range parts {
			if *p.account != 1 {
				t.Errorf("a part was sent by busy account %d", *p.account)
			}
		}
	})
}

func TestStagedUploadReportsTheFirstFailure(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		broken := errors.New("broken account")
		s := stagedServer(t, database, 3, func(ctx context.Context, id tg.AccountID) error {
			if id == 2 {
				return broken
			}
			<-ctx.Done() // the failure must stop the other parts
			return ctx.Err()
		})
		if err := putStaged(t, s, pipelinePayload(3*contenthash.SegmentSize, 4)); !errors.Is(err, broken) {
			t.Fatalf("err = %v, want the failed part's", err)
		}
		var state string
		if err := s.db.QueryRowContext(t.Context(), "SELECT state FROM upload_sessions").Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("session is %q, %v", state, err)
		}
	})
}

// A worker finds no account while the only other one still sends, and that one
// is gone before the first can put its part back.
func TestSendPartsRetriesAfterTheLastOtherWorker(t *testing.T) {
	var mu sync.Mutex
	attempts, started, firstSent := 0, make(chan struct{}), make(chan struct{})
	admit := func(context.Context) (func(), bool) { return func() {}, true }
	send := func(_ context.Context, p *uploadPart) error {
		if p.No == 1 {
			<-started
			close(firstSent)
			return nil
		}
		mu.Lock()
		attempts++
		first := attempts == 1
		mu.Unlock()
		if first {
			close(started)
			<-firstSent
			time.Sleep(50 * time.Millisecond) // let the other worker leave
			return accounts.ErrNoAccount{}
		}
		return nil
	}
	if err := sendParts(t.Context(), []uploadPart{{No: 1}, {No: 2}}, admit, send); err != nil || attempts != 2 {
		t.Fatalf("err = %v after %d attempts", err, attempts)
	}

	// With no other part on its way there is nothing to wait for.
	calls := 0
	err := sendParts(t.Context(), []uploadPart{{No: 1}, {No: 2}}, func(context.Context) (func(), bool) { return nil, false },
		func(context.Context, *uploadPart) error { calls++; return accounts.ErrNoAccount{} })
	if !errors.As(err, new(accounts.ErrNoAccount)) || calls != 1 {
		t.Fatalf("err = %v after %d calls", err, calls)
	}
}

func TestStagedUploadFitsTheChannelRoom(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		data := pipelinePayload(3*contenthash.SegmentSize, 5)
		s := stagedServer(t, database, 3, func(context.Context, tg.AccountID) error { return nil })
		correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.channel-max-messages','10',?)", time.Now().UTC())
		correctnessSQL(t, s, "UPDATE channels SET message_count = 9")
		if err := putStaged(t, s, data); err != nil {
			t.Fatal(err)
		}
		if got, parts := readStagedFile(t, s); !bytes.Equal(got, data) || len(parts) != 1 {
			t.Fatalf("stored %d bytes in %d parts, want one part for the last free post", len(got), len(parts))
		}
	})
}

func TestExtraUploadSlots(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s := stagedServer(t, database, 4, nil) // four bots with two parts each: eight slots
		if s.extraUploadSlot(ctx, 1) {
			t.Fatal("extra slot without a first one")
		}
		if err := s.acquireUploadSlot(ctx, 1); err != nil {
			t.Fatal(err)
		}
		s.uploadWaiting[2] = time.Now()
		if s.extraUploadSlot(ctx, 1) {
			t.Fatal("extra slot while another user waits")
		}
		delete(s.uploadWaiting, 2)
		extra := 0
		for s.extraUploadSlot(ctx, 1) {
			extra++
		}
		if extra != 3 || len(s.uploadWork) != 4 {
			t.Fatalf("%d extra slots, %d in use, want half of 8", extra, len(s.uploadWork))
		}
		for range extra + 1 {
			s.releaseUploadSlot(1)
		}
		correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.upload-concurrency','1',?)", time.Now().UTC())
		if err := s.acquireUploadSlot(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if s.extraUploadSlot(ctx, 1) {
			t.Fatal("extra slot beyond the configured concurrency")
		}
	})
}
