package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

// fakeRunner is a runner on the in-memory fake: bot 1, user 2, channel 77.
func fakeRunner(s tg.Storage) *runner {
	return &runner{
		s: s, bot: 1, user: 2, peer: tg.Peer{ChannelID: 77},
		seed: 1, throughputMiB: 1,
		created: make(map[tg.AccountID][]int),
	}
}

// corruptReads flips the first byte of every window read by account acct.
type corruptReads struct {
	*fake.Storage
	acct tg.AccountID
}

func (c *corruptReads) ReadRange(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	b, err := c.Storage.ReadRange(ctx, acct, ref, offset, limit)
	if err == nil && acct == c.acct && len(b) > 0 {
		b = append([]byte(nil), b...)
		b[0] ^= 0xff
	}
	return b, err
}

// TestExperimentsSucceedOnTheFake: the baseline, so that the failure tests
// below fail for the injected fault only.
func TestExperimentsSucceedOnTheFake(t *testing.T) {
	for _, run := range []func(*runner, context.Context, *section) error{(*runner).copyDocs, (*runner).throughput} {
		r := fakeRunner(fake.New(fake.Options{}))
		if err := run(r, context.Background(), &section{}); err != nil {
			t.Fatalf("experiment on a healthy fake: %v", err)
		}
	}
}

// TestCopyFailuresFailTheExperiment: a copy RPC error or a copy whose bytes
// differ is recorded in the table and also fails the experiment (a non-zero
// exit), so the runner can serve as a release gate.
func TestCopyFailuresFailTheExperiment(t *testing.T) {
	boom := errors.New("copy rpc failed")
	f := fake.New(fake.Options{})
	f.FailNext("CopyDocument", boom)
	var sec section
	if err := fakeRunner(f).copyDocs(context.Background(), &sec); !errors.Is(err, boom) {
		t.Fatalf("copy with a failed CopyDocument: err = %v, want it", err)
	}
	if !strings.Contains(sec.String(), boom.Error()) {
		t.Fatalf("table does not record the failure:\n%s", sec.String())
	}

	sec.Reset()
	err := fakeRunner(&corruptReads{Storage: fake.New(fake.Options{}), acct: 1}).copyDocs(context.Background(), &sec)
	if err == nil || !strings.Contains(err.Error(), "bytes differ") {
		t.Fatalf("copy read back with differing bytes: err = %v, want a failure", err)
	}
	if !strings.Contains(sec.String(), "bytes differ") {
		t.Fatalf("table does not record the mismatch:\n%s", sec.String())
	}
}

// TestThroughputFailuresFailTheExperiment: a failed read or windows whose
// bytes differ fail the throughput experiment after the table is complete.
func TestThroughputFailuresFailTheExperiment(t *testing.T) {
	boom := errors.New("read rpc failed")
	f := fake.New(fake.Options{})
	f.FailNext("ReadRange", boom)
	var sec section
	if err := fakeRunner(f).throughput(context.Background(), &sec); !errors.Is(err, boom) {
		t.Fatalf("throughput with a failed read: err = %v, want it", err)
	}
	if rows := strings.Count(sec.String(), "| read "); rows != 7 {
		t.Fatalf("table has %d read rows, want all 7 recorded before failing:\n%s", rows, sec.String())
	}

	sec.Reset()
	err := fakeRunner(&corruptReads{Storage: fake.New(fake.Options{}), acct: 2}).throughput(context.Background(), &sec)
	if err == nil || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("throughput with differing bytes: err = %v, want a failure", err)
	}
}

// TestUploadConnectionsExperiment: every connection count gets its own
// storage, closed after its runs, and every in-flight setting gets a row; a
// failed piece is recorded and fails the experiment.
func TestUploadConnectionsExperiment(t *testing.T) {
	main := fake.New(fake.Options{})
	r := fakeRunner(main)
	r.uploadConns, r.uploadInflight = []int{0, 1, 4}, []int{4, 8}
	var opened []int
	closed := 0
	var last *fake.Storage
	r.openUploadEnv = func(ctx context.Context, conns int) (tg.Storage, tg.AccountID, func() error, error) {
		opened = append(opened, conns)
		last = fake.New(fake.Options{})
		return last, 1, func() error { closed++; return nil }, nil
	}
	var sec section
	if err := r.uploadConnections(context.Background(), &sec); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 3 || closed != 3 || r.s != tg.Storage(main) {
		t.Fatalf("opened %v, closed %d, runner storage restored %v", opened, closed, r.s == tg.Storage(main))
	}
	if rows := strings.Count(sec.String(), " | ok |"); rows != 6 {
		t.Fatalf("%d successful rows, want 6:\n%s", rows, sec.String())
	}
	if got := last.Stats().Calls["SavePiece"]; got != 2*2 { // 1 MiB = 2 pieces, two runs
		t.Fatalf("last storage saved %d pieces", got)
	}

	boom := errors.New("save rpc failed")
	r.openUploadEnv = func(ctx context.Context, conns int) (tg.Storage, tg.AccountID, func() error, error) {
		f := fake.New(fake.Options{})
		f.FailNext("SavePiece", boom)
		return f, 1, func() error { closed++; return nil }, nil
	}
	sec.Reset()
	closed = 0
	if err := r.uploadConnections(context.Background(), &sec); !errors.Is(err, boom) || closed != 1 {
		t.Fatalf("failed upload: err %v, closed %d", err, closed)
	}
	if !strings.Contains(sec.String(), boom.Error()) {
		t.Fatalf("table does not record the failure:\n%s", sec.String())
	}
}

func TestParseCounts(t *testing.T) {
	if got, err := parseCounts("0, 2,4", 0, 16); err != nil || len(got) != 3 || got[1] != 2 {
		t.Fatalf("parseCounts = %v, %v", got, err)
	}
	for _, bad := range []string{"", "1,x", "17", "-1"} {
		if _, err := parseCounts(bad, 0, 16); err == nil {
			t.Fatalf("parseCounts(%q) accepted", bad)
		}
	}
}
