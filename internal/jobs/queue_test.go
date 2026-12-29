package jobs_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

// t0 has a sub-microsecond component on purpose: stored times are
// truncated to microseconds, and every comparison below must still hold.
var t0 = time.Date(2026, 12, 2, 10, 0, 0, 123456789, time.UTC)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newQueue(d *db.DB) (*jobs.Queue, *fakeClock) {
	clk := &fakeClock{t: t0}
	return jobs.New(d, clk.Now), clk
}

func micro(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func getJob(t *testing.T, q *jobs.Queue, id int64) *jobs.JobRow {
	t.Helper()
	r, err := q.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get job %d: %v", id, err)
	}
	return r
}

func countRows(t *testing.T, d *db.DB, where string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRowContext(context.Background(),
		d.Rebind(`SELECT COUNT(*) FROM jobs WHERE `+where), args...).Scan(&n); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	return n
}

// waitFor polls cond until it holds or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitState(t *testing.T, q *jobs.Queue, id int64, state string) *jobs.JobRow {
	t.Helper()
	var r *jobs.JobRow
	waitFor(t, 10*time.Second, fmt.Sprintf("job %d to be %s", id, state), func() bool {
		r = getJob(t, q, id)
		return r.State == state
	})
	return r
}

// lockedBuffer collects worker logs from several goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startWorker runs jobs.Run in the background and returns a function that
// stops it and waits for it to return.
func startWorker(t *testing.T, q *jobs.Queue, handlers map[string]jobs.Handler, opts jobs.WorkerOpts) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.Run(ctx, q, handlers, opts)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("worker did not stop within 10s of cancellation")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func testOpts() jobs.WorkerOpts {
	return jobs.WorkerOpts{
		Concurrency:  2,
		Lease:        30 * time.Second,
		PollInterval: 5 * time.Millisecond,
		MaxAttempts:  3,
		Backoff:      func(attempt int) time.Duration { return time.Duration(attempt) * 10 * time.Second },
		Logger:       slog.New(slog.DiscardHandler),
	}
}

func TestRunsDueJobsOnly(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		kinds := []string{"caption"}

		id, err := q.Enqueue(ctx, "caption", map[string]int{"node": 42}, jobs.At(clk.Now().Add(time.Minute)))
		if err != nil {
			t.Fatal(err)
		}
		// A due job of another kind must not be handed to this claimer.
		if _, err := q.Enqueue(ctx, "purge", nil); err != nil {
			t.Fatal(err)
		}

		if j, err := q.Claim(ctx, "A", kinds, 30*time.Second); err != nil || j != nil {
			t.Fatalf("claim before due = %+v, %v; want nil, nil", j, err)
		}
		clk.Advance(59 * time.Second)
		if j, err := q.Claim(ctx, "A", kinds, 30*time.Second); err != nil || j != nil {
			t.Fatalf("claim 1s before due = %+v, %v; want nil, nil", j, err)
		}
		clk.Advance(time.Second)
		j, err := q.Claim(ctx, "A", kinds, 30*time.Second)
		if err != nil || j == nil {
			t.Fatalf("claim when due = %+v, %v; want the job", j, err)
		}
		if j.ID != id || j.Kind != "caption" || j.Attempts != 0 {
			t.Fatalf("claimed %+v, want id %d kind caption attempts 0", j, id)
		}
		if !j.RunAt.Equal(micro(t0.Add(time.Minute))) {
			t.Fatalf("RunAt = %v, want %v", j.RunAt, micro(t0.Add(time.Minute)))
		}
		var payload map[string]int
		if err := json.Unmarshal(j.Payload, &payload); err != nil || payload["node"] != 42 {
			t.Fatalf("payload = %s (%v), want {\"node\":42}", j.Payload, err)
		}
		// A leased job is not handed out twice.
		if j2, err := q.Claim(ctx, "B", kinds, 30*time.Second); err != nil || j2 != nil {
			t.Fatalf("second claim = %+v, %v; want nil, nil", j2, err)
		}
		r := getJob(t, q, id)
		if r.State != jobs.StateRunning || r.LeaseOwner != "A" || r.LeaseUntil == nil ||
			!r.LeaseUntil.Equal(micro(clk.Now().Add(30*time.Second))) {
			t.Fatalf("row after claim = %+v", r)
		}
	})
}

func TestClaimOrdersByRunAt(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		late, _ := q.Enqueue(ctx, "k", nil, jobs.At(clk.Now().Add(-time.Second)))
		early, _ := q.Enqueue(ctx, "k", nil, jobs.At(clk.Now().Add(-time.Minute)))
		for _, want := range []int64{early, late} {
			j, err := q.Claim(ctx, "A", nil, time.Minute)
			if err != nil || j == nil || j.ID != want {
				t.Fatalf("claim = %+v, %v; want job %d", j, err, want)
			}
		}
	})
}

func TestDedupeCoalesces(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		key := "caption:42"

		id1, err := q.Enqueue(ctx, "caption", map[string]int{"v": 1}, jobs.Dedupe(key))
		if err != nil {
			t.Fatal(err)
		}
		id2, err := q.Enqueue(ctx, "caption", map[string]int{"v": 2}, jobs.Dedupe(key))
		if err != nil {
			t.Fatal(err)
		}
		if id1 != id2 {
			t.Fatalf("dedupe enqueue returned %d and %d, want the same id", id1, id2)
		}
		if n := countRows(t, d, `dedupe_key = ?`, key); n != 1 {
			t.Fatalf("%d rows with key, want 1", n)
		}

		j, err := q.Claim(ctx, "A", nil, 30*time.Second)
		if err != nil || j == nil || j.ID != id1 || j.DedupeKey != key {
			t.Fatalf("claim = %+v, %v", j, err)
		}

		if err := q.Complete(ctx, id1, "A"); err != nil {
			t.Fatal(err)
		}
		id3, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key))
		if err != nil {
			t.Fatal(err)
		}
		if id3 == id1 {
			t.Fatal("enqueue after completion reused the finished job")
		}
		if n := countRows(t, d, `dedupe_key = ?`, key); n != 2 {
			t.Fatalf("%d rows with key, want 2", n)
		}
		// Jobs without a key never coalesce.
		a, _ := q.Enqueue(ctx, "caption", nil)
		b, _ := q.Enqueue(ctx, "caption", nil)
		if a == b {
			t.Fatal("keyless enqueues coalesced")
		}
	})
}

func TestDedupeConcurrent(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		const n = 16
		ids := make([]int64, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ids[i], errs[i] = q.Enqueue(ctx, "caption", nil, jobs.Dedupe("caption:7"))
			}()
		}
		close(start)
		wg.Wait()
		for i := range n {
			if errs[i] != nil {
				t.Fatalf("enqueue %d: %v", i, errs[i])
			}
			if ids[i] != ids[0] {
				t.Fatalf("enqueue %d returned id %d, enqueue 0 returned %d", i, ids[i], ids[0])
			}
		}
		if c := countRows(t, d, `dedupe_key = ?`, "caption:7"); c != 1 {
			t.Fatalf("%d rows, want 1", c)
		}
	})
}

func TestExpiredLeaseIsReclaimed_StaleOwnerCannotComplete(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)

		if j, err := q.Claim(ctx, "A", nil, 30*time.Second); err != nil || j == nil {
			t.Fatalf("A claim = %+v, %v", j, err)
		}
		clk.Advance(29 * time.Second)
		if j, err := q.Claim(ctx, "B", nil, 30*time.Second); err != nil || j != nil {
			t.Fatalf("B claim within A's lease = %+v, %v; want nil", j, err)
		}
		clk.Advance(2 * time.Second)
		j, err := q.Claim(ctx, "B", nil, 30*time.Second)
		if err != nil || j == nil || j.ID != id {
			t.Fatalf("B claim after expiry = %+v, %v; want job %d", j, err, id)
		}

		stale := errors.New("late result")
		for name, op := range map[string]func() error{
			"Complete":  func() error { return q.Complete(ctx, id, "A") },
			"Heartbeat": func() error { return q.Heartbeat(ctx, id, "A", time.Minute) },
			"Fail":      func() error { return q.Fail(ctx, id, "A", stale, clk.Now()) },
			"Dead":      func() error { return q.Dead(ctx, id, "A", stale) },
			"Retry":     func() error { return q.Retry(ctx, id, "A", clk.Now(), stale) },
		} {
			if err := op(); !errors.Is(err, jobs.ErrLeaseLost) {
				t.Fatalf("stale %s = %v, want ErrLeaseLost", name, err)
			}
		}
		// Reclaiming an expired lease counts as an attempt (the previous
		// run never reported back).
		if j.Attempts != 1 {
			t.Fatalf("reclaimed job attempts = %d, want 1", j.Attempts)
		}
		if r := getJob(t, q, id); r.State != jobs.StateRunning || r.LeaseOwner != "B" || r.Attempts != 1 {
			t.Fatalf("stale owner changed the row: %+v", r)
		}

		if err := q.Complete(ctx, id, "B"); err != nil {
			t.Fatalf("B complete: %v", err)
		}
		if r := getJob(t, q, id); r.State != jobs.StateDone || r.FinishedAt == nil || !r.FinishedAt.Equal(micro(clk.Now())) {
			t.Fatalf("after complete: %+v; want done with finished_at %v", r, micro(clk.Now()))
		}
		if err := q.Complete(ctx, id, "B"); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("second complete = %v, want ErrLeaseLost", err)
		}
		if err := q.Complete(ctx, 999999, "B"); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("complete of missing job = %v, want ErrLeaseLost", err)
		}
	})
}

func TestHeartbeatExtendsLease(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)
		if _, err := q.Claim(ctx, "A", nil, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		clk.Advance(20 * time.Second)
		if err := q.Heartbeat(ctx, id, "A", 30*time.Second); err != nil {
			t.Fatal(err)
		}
		clk.Advance(20 * time.Second) // 40s after claim, 20s after heartbeat
		if j, err := q.Claim(ctx, "B", nil, 30*time.Second); err != nil || j != nil {
			t.Fatalf("claim of heartbeated job = %+v, %v; want nil", j, err)
		}
		clk.Advance(11 * time.Second)
		if j, err := q.Claim(ctx, "B", nil, 30*time.Second); err != nil || j == nil {
			t.Fatalf("claim after extended lease expired = %+v, %v", j, err)
		}
	})
}

func TestFailAndDeadRecordAttempts(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("k"))
		if _, err := q.Claim(ctx, "A", nil, time.Minute); err != nil {
			t.Fatal(err)
		}
		retry := clk.Now().Add(time.Hour)
		if err := q.Fail(ctx, id, "A", errors.New("rpc timeout"), retry); err != nil {
			t.Fatal(err)
		}
		r := getJob(t, q, id)
		if r.State != jobs.StatePending || r.Attempts != 1 || r.LastError != "rpc timeout" ||
			!r.RunAt.Equal(micro(retry)) || r.LeaseOwner != "" || r.LeaseUntil != nil || r.FinishedAt != nil {
			t.Fatalf("after Fail: %+v", r)
		}
		clk.Advance(time.Hour)
		if _, err := q.Claim(ctx, "B", nil, time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := q.Dead(ctx, id, "B", errors.New("chat not found")); err != nil {
			t.Fatal(err)
		}
		r = getJob(t, q, id)
		if r.State != jobs.StateDead || r.Attempts != 2 || r.LastError != "chat not found" ||
			r.FinishedAt == nil || !r.FinishedAt.Equal(micro(clk.Now())) {
			t.Fatalf("after Dead: %+v", r)
		}
		// A dead job releases its dedupe key and is never claimed again.
		if j, err := q.Claim(ctx, "C", nil, time.Minute); err != nil || j != nil {
			t.Fatalf("claim of dead job = %+v, %v", j, err)
		}
		if nid, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("k")); err != nil || nid == id {
			t.Fatalf("enqueue after dead = %d, %v; want a new job", nid, err)
		}
	})
}

func TestRetryAfterDoesNotConsumeAttempts(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)

		calls := make(chan time.Time)
		h := func(ctx context.Context, j *jobs.Job) error {
			at := clk.Now().Add(38 * time.Second)
			calls <- at
			return jobs.RetryAfter{At: at, Cause: errors.New("FLOOD_WAIT_38")}
		}
		opts := testOpts()
		opts.MaxAttempts = 3
		stop := startWorker(t, q, map[string]jobs.Handler{"caption": h}, opts)

		var last time.Time
		for i := range 5 {
			select {
			case last = <-calls:
			case <-time.After(10 * time.Second):
				t.Fatalf("handler call %d did not happen", i+1)
			}
			if i < 4 {
				waitFor(t, 10*time.Second, "reschedule", func() bool {
					r := getJob(t, q, id)
					return r.State == jobs.StatePending && r.RunAt.Equal(micro(last))
				})
				clk.Advance(38 * time.Second)
			}
		}
		stop()

		r := getJob(t, q, id)
		if r.State != jobs.StatePending || r.Attempts != 0 || !r.RunAt.Equal(micro(last)) {
			t.Fatalf("after 5 RetryAfter: state=%s attempts=%d run_at=%v; want pending, 0, %v",
				r.State, r.Attempts, r.RunAt, micro(last))
		}
		if !strings.Contains(r.LastError, "FLOOD_WAIT_38") {
			t.Fatalf("last_error = %q, want the cause", r.LastError)
		}
	})
}

func TestPermanentGoesDead(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		id, _ := q.Enqueue(ctx, "purge", nil)
		var mu sync.Mutex
		calls := 0
		h := func(ctx context.Context, j *jobs.Job) error {
			mu.Lock()
			calls++
			mu.Unlock()
			return jobs.Permanent{Cause: errors.New("MESSAGE_ID_INVALID")}
		}
		opts := testOpts()
		opts.MaxAttempts = 10
		stop := startWorker(t, q, map[string]jobs.Handler{"purge": h}, opts)
		r := waitState(t, q, id, jobs.StateDead)
		stop()
		if !strings.Contains(r.LastError, "MESSAGE_ID_INVALID") || r.Attempts != 1 {
			t.Fatalf("dead row: %+v", r)
		}
		mu.Lock()
		defer mu.Unlock()
		if calls != 1 {
			t.Fatalf("handler ran %d times, want 1", calls)
		}
	})
}

func TestPlainErrorsBackOffThenDie(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)
		calls := make(chan struct{}, 10)
		h := func(ctx context.Context, j *jobs.Job) error {
			calls <- struct{}{}
			return fmt.Errorf("attempt %d failed", j.Attempts+1)
		}
		opts := testOpts() // MaxAttempts 3, Backoff(n) = n*10s
		startWorker(t, q, map[string]jobs.Handler{"caption": h}, opts)

		for attempt := 1; attempt <= 2; attempt++ {
			var r *jobs.JobRow
			waitFor(t, 10*time.Second, fmt.Sprintf("failure %d", attempt), func() bool {
				r = getJob(t, q, id)
				return r.Attempts == attempt
			})
			want := micro(clk.Now().Add(time.Duration(attempt) * 10 * time.Second))
			if r.State != jobs.StatePending || !r.RunAt.Equal(want) ||
				r.LastError != fmt.Sprintf("attempt %d failed", attempt) {
				t.Fatalf("after failure %d: %+v, want pending run_at %v", attempt, r, want)
			}
			clk.Advance(time.Duration(attempt)*10*time.Second - time.Second)
			time.Sleep(50 * time.Millisecond) // several polls: not due yet
			if len(calls) != attempt {
				t.Fatalf("job ran before its backoff elapsed (%d calls)", len(calls))
			}
			clk.Advance(time.Second)
		}
		r := waitState(t, q, id, jobs.StateDead)
		if r.Attempts != 3 || r.LastError != "attempt 3 failed" {
			t.Fatalf("dead row: %+v", r)
		}
		if len(calls) != 3 {
			t.Fatalf("handler ran %d times, want 3", len(calls))
		}
	})
}

func TestHandlerPanicIsFailure(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)
		h := func(ctx context.Context, j *jobs.Job) error { panic("boom: nil message") }
		startWorker(t, q, map[string]jobs.Handler{"caption": h}, testOpts())
		var r *jobs.JobRow
		waitFor(t, 10*time.Second, "panic recorded", func() bool {
			r = getJob(t, q, id)
			return r.Attempts == 1
		})
		if r.State != jobs.StatePending || !strings.Contains(r.LastError, "panic") ||
			!strings.Contains(r.LastError, "boom: nil message") {
			t.Fatalf("after panic: %+v", r)
		}
	})
}

func TestShutdownReleasesInFlightJob(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)
		started := make(chan struct{})
		finished := make(chan struct{})
		h := func(ctx context.Context, j *jobs.Job) error {
			close(started)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond) // cleanup Run must wait for
			close(finished)
			return ctx.Err()
		}
		stop := startWorker(t, q, map[string]jobs.Handler{"caption": h}, testOpts())
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("handler not started")
		}
		stop()
		select {
		case <-finished:
		default:
			t.Fatal("Run returned before the in-flight handler finished")
		}
		r := getJob(t, q, id)
		if r.State != jobs.StatePending || r.Attempts != 0 || r.LeaseOwner != "" {
			t.Fatalf("after shutdown: %+v; want pending, 0 attempts, no owner", r)
		}
	})
}

func TestLeaseLostCancelsHandler(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)
		started := make(chan struct{})
		cancelled := make(chan struct{})
		h := func(ctx context.Context, j *jobs.Job) error {
			close(started)
			select {
			case <-ctx.Done():
				close(cancelled)
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return nil
			}
		}
		opts := testOpts()
		opts.Concurrency = 1
		opts.Lease = 150 * time.Millisecond // heartbeat every 50ms of real time
		startWorker(t, q, map[string]jobs.Handler{"caption": h}, opts)
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("handler not started")
		}

		// Steal the job: jump past the lease and claim it as someone else.
		// A heartbeat may land between the jump and the claim, so retry.
		var stolen *jobs.Job
		waitFor(t, 10*time.Second, "steal", func() bool {
			clk.Advance(time.Second)
			j, err := q.Claim(ctx, "thief", nil, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			stolen = j
			return j != nil
		})
		if stolen.ID != id {
			t.Fatalf("stole job %d, want %d", stolen.ID, id)
		}
		select {
		case <-cancelled:
		case <-time.After(10 * time.Second):
			t.Fatal("handler ctx not cancelled after lease loss")
		}
		time.Sleep(50 * time.Millisecond)
		if r := getJob(t, q, id); r.State != jobs.StateRunning || r.LeaseOwner != "thief" || r.Attempts != 1 {
			t.Fatalf("worker overwrote the stolen job: %+v", r)
		}
	})
}

func TestConcurrentSQLiteWriters(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)

		var mu sync.Mutex
		handled := map[int64]int{}
		h := func(ctx context.Context, j *jobs.Job) error {
			mu.Lock()
			handled[j.ID]++
			mu.Unlock()
			return nil
		}
		logs := &lockedBuffer{}
		opts := testOpts()
		opts.Concurrency = 8
		opts.Logger = slog.New(slog.NewTextHandler(logs, nil))
		stop := startWorker(t, q, map[string]jobs.Handler{"caption": h}, opts)

		const writers, perWriter = 16, 50
		var wg sync.WaitGroup
		errs := make(chan error, writers*perWriter)
		for w := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range perWriter {
					if _, err := q.Enqueue(ctx, "caption", map[string]int{"w": w, "i": i}); err != nil {
						errs <- err
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("enqueue: %v", err)
		}
		waitFor(t, 60*time.Second, "all jobs done", func() bool {
			return countRows(t, d, `state = 'done'`) == writers*perWriter
		})
		stop()

		if n := countRows(t, d, `state <> 'done'`); n != 0 {
			t.Fatalf("%d jobs not done", n)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(handled) != writers*perWriter {
			t.Fatalf("handled %d distinct jobs, want %d", len(handled), writers*perWriter)
		}
		for id, n := range handled {
			if n != 1 {
				t.Fatalf("job %d handled %d times", id, n)
			}
		}
		out := logs.String()
		for _, bad := range []string{"SQLITE_BUSY", "database is locked"} {
			if strings.Contains(out, bad) {
				t.Fatalf("worker logged %q:\n%s", bad, out)
			}
		}
		if strings.Contains(out, "level=ERROR") {
			t.Fatalf("worker logged errors:\n%s", out)
		}
	})
}

func TestList(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		a, _ := q.Enqueue(ctx, "caption", map[string]int{"n": 1}, jobs.Dedupe("x"))
		b, _ := q.Enqueue(ctx, "purge", nil)
		c, _ := q.Enqueue(ctx, "caption", nil)
		if _, err := q.Claim(ctx, "A", []string{"purge"}, time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := q.Complete(ctx, b, "A"); err != nil {
			t.Fatal(err)
		}

		all, err := q.List(ctx, jobs.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != 3 || all[0].ID != c || all[1].ID != b || all[2].ID != a {
			t.Fatalf("List() ids = %v, want newest first [%d %d %d]", ids(all), c, b, a)
		}
		if all[2].DedupeKey != "x" || string(all[2].Payload) != `{"n":1}` || !all[2].CreatedAt.Equal(micro(t0)) {
			t.Fatalf("row a = %+v", all[2])
		}
		pending, _ := q.List(ctx, jobs.ListFilter{State: jobs.StatePending})
		if len(pending) != 2 || pending[0].ID != c || pending[1].ID != a {
			t.Fatalf("pending ids = %v", ids(pending))
		}
		caps, _ := q.List(ctx, jobs.ListFilter{Kind: "caption", Limit: 1})
		if len(caps) != 1 || caps[0].ID != c {
			t.Fatalf("caption limit 1 ids = %v", ids(caps))
		}
		older, _ := q.List(ctx, jobs.ListFilter{BeforeID: c})
		if len(older) != 2 || older[0].ID != b {
			t.Fatalf("before %d ids = %v", c, ids(older))
		}
		if _, err := q.Get(ctx, 424242); !errors.Is(err, jobs.ErrNotFound) {
			t.Fatalf("Get missing = %v, want ErrNotFound", err)
		}
	})
}

func ids(rows []jobs.JobRow) []int64 {
	out := make([]int64, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

func TestDedupeDoesNotCoalesceIntoRunningJob(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		const key = "caption:42"
		first, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key))
		if err != nil {
			t.Fatal(err)
		}
		if j, err := q.Claim(ctx, "A", nil, time.Minute); err != nil || j == nil || j.ID != first {
			t.Fatalf("claim = %+v, %v", j, err)
		}
		// The running job may already have read the old state; a change made
		// now needs a run of its own.
		second, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key))
		if err != nil {
			t.Fatal(err)
		}
		if second == first {
			t.Fatal("enqueue coalesced into the running job")
		}
		third, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key))
		if err != nil || third != second {
			t.Fatalf("third enqueue = %d, %v; want the pending job %d", third, err, second)
		}
		if n := countRows(t, d, `dedupe_key = ?`, key); n != 2 {
			t.Fatalf("%d rows with key, want 2", n)
		}
	})
}

func TestSameKeyNeverRunsConcurrently(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		first, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("k"))
		if j, err := q.Claim(ctx, "A", nil, 30*time.Second); err != nil || j == nil {
			t.Fatalf("claim = %+v, %v", j, err)
		}
		second, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("k"))
		other, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("other"))

		// The pending follow-up waits for the running job; other keys do not.
		j, err := q.Claim(ctx, "B", nil, 30*time.Second)
		if err != nil || j == nil || j.ID != other {
			t.Fatalf("claim = %+v, %v; want the other key's job %d", j, err, other)
		}
		if err := q.Complete(ctx, other, "B"); err != nil {
			t.Fatal(err)
		}
		if j, err := q.Claim(ctx, "B", nil, 30*time.Second); err != nil || j != nil {
			t.Fatalf("claim while key k is running = %+v, %v; want nil", j, err)
		}
		if err := q.Complete(ctx, first, "A"); err != nil {
			t.Fatal(err)
		}
		j, err = q.Claim(ctx, "B", nil, 30*time.Second)
		if err != nil || j == nil || j.ID != second {
			t.Fatalf("claim after the running job finished = %+v, %v; want %d", j, err, second)
		}

		// With the running job's lease expired, exactly one of the two jobs
		// of the key runs at a time.
		third, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("k"))
		clk.Advance(31 * time.Second)
		j, err = q.Claim(ctx, "C", []string{"caption"}, 30*time.Second)
		if err != nil || j == nil {
			t.Fatalf("claim after expiry = %+v, %v", j, err)
		}
		if j.ID != second && j.ID != third {
			t.Fatalf("claimed %d, want %d or %d", j.ID, second, third)
		}
		if j2, err := q.Claim(ctx, "D", nil, 30*time.Second); err != nil || j2 != nil {
			t.Fatalf("second claim for key k = %+v, %v; want nil", j2, err)
		}
	})
}

// TestSameKeyConcurrentClaims races many claimers over a key that has both
// an expired running job and a pending job: at most one may win.
func TestSameKeyConcurrentClaims(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		for round := range 30 {
			key := fmt.Sprintf("k%d", round)
			if _, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key)); err != nil {
				t.Fatal(err)
			}
			if j, err := q.Claim(ctx, "seed", nil, time.Second); err != nil || j == nil {
				t.Fatalf("seed claim = %+v, %v", j, err)
			}
			if _, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key)); err != nil {
				t.Fatal(err)
			}
			clk.Advance(2 * time.Second)

			const n = 8
			var wg sync.WaitGroup
			got := make([]*jobs.Job, n)
			errs := make([]error, n)
			start := make(chan struct{})
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					got[i], errs[i] = q.Claim(ctx, fmt.Sprintf("w%d", i), nil, time.Hour)
				}()
			}
			close(start)
			wg.Wait()
			won := 0
			for i := range n {
				if errs[i] != nil {
					t.Fatalf("round %d claim %d: %v", round, i, errs[i])
				}
				if got[i] != nil {
					won++
				}
			}
			if won > 1 {
				t.Fatalf("round %d: %d claimers got a job of the same key", round, won)
			}
			// Finish everything running before the next round.
			rows, err := q.List(ctx, jobs.ListFilter{State: jobs.StateRunning})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if err := q.Complete(ctx, r.ID, r.LeaseOwner); err != nil {
					t.Fatal(err)
				}
			}
			for {
				j, err := q.Claim(ctx, "drain", nil, time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				if j == nil {
					break
				}
				if err := q.Complete(ctx, j.ID, "drain"); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

func TestFailFoldsIntoPendingDuplicate(t *testing.T) {
	for _, op := range []string{"Fail", "Retry"} {
		t.Run(op, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
				ctx := context.Background()
				q, clk := newQueue(d)
				first, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("k"))
				if _, err := q.Claim(ctx, "A", nil, time.Minute); err != nil {
					t.Fatal(err)
				}
				second, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("k"))

				// The running job cannot go back to pending next to the
				// pending one; its retry folds into it instead.
				at := clk.Now().Add(time.Hour)
				cause := errors.New("FLOOD_WAIT_3600")
				var err error
				wantAttempts := 1
				if op == "Fail" {
					err = q.Fail(ctx, first, "A", cause, at)
				} else {
					err = q.Retry(ctx, first, "A", at, cause)
					wantAttempts = 0
				}
				if err != nil {
					t.Fatalf("%s: %v", op, err)
				}
				r1 := getJob(t, q, first)
				if r1.State != jobs.StateDone || r1.FinishedAt == nil ||
					!strings.Contains(r1.LastError, "superseded") || !strings.Contains(r1.LastError, "FLOOD_WAIT_3600") {
					t.Fatalf("folded job: %+v", r1)
				}
				r2 := getJob(t, q, second)
				if r2.State != jobs.StatePending || !r2.RunAt.Equal(micro(at)) || r2.Attempts != wantAttempts {
					t.Fatalf("pending duplicate: %+v; want run_at %v attempts %d", r2, micro(at), wantAttempts)
				}
				if n := countRows(t, d, `dedupe_key = 'k' AND state = 'pending'`); n != 1 {
					t.Fatalf("%d pending rows for the key, want 1", n)
				}
			})
		})
	}
}

func TestRepeatedLeaseExpiryGoesDead(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)
		// Two runs that never report back (crashed process).
		for _, owner := range []string{"ghost1", "ghost2"} {
			if j, err := q.Claim(ctx, owner, nil, 30*time.Second); err != nil || j == nil {
				t.Fatalf("%s claim = %+v, %v", owner, j, err)
			}
			clk.Advance(31 * time.Second)
		}
		var mu sync.Mutex
		calls := 0
		h := func(ctx context.Context, j *jobs.Job) error {
			mu.Lock()
			calls++
			mu.Unlock()
			return nil
		}
		opts := testOpts()
		opts.MaxAttempts = 2
		stop := startWorker(t, q, map[string]jobs.Handler{"caption": h}, opts)
		r := waitState(t, q, id, jobs.StateDead)
		stop()
		if r.Attempts != 2 || r.LastError != "attempts exhausted" || r.FinishedAt == nil {
			t.Fatalf("abandoned job: %+v", r)
		}
		mu.Lock()
		defer mu.Unlock()
		if calls != 0 {
			t.Fatalf("handler ran %d times, want 0", calls)
		}
	})
}

func TestHeartbeatAfterLeaseExpiryIsLeaseLost(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe("caption:1"))
		if _, err := q.Claim(ctx, "A", nil, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		until := micro(clk.Now().Add(30 * time.Second))
		// Claim treats lease_until <= now as expired; so must Heartbeat, or a
		// worker back from an outage would revive a lease that a same-key
		// sibling already relies on being gone.
		clk.Advance(30 * time.Second)
		if err := q.Heartbeat(ctx, id, "A", 30*time.Second); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("heartbeat on expired lease = %v, want ErrLeaseLost", err)
		}
		if r := getJob(t, q, id); r.LeaseUntil == nil || !r.LeaseUntil.Equal(until) {
			t.Fatalf("expired heartbeat changed lease_until: %+v", r)
		}
	})
}

func TestDedupeKindMismatchIsRejected(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		const key = "msg:42"
		id, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key))
		if err != nil {
			t.Fatal(err)
		}
		// Against a pending job of another kind.
		if _, err := q.Enqueue(ctx, "delete", nil, jobs.Dedupe(key)); !errors.Is(err, jobs.ErrDedupeKindMismatch) {
			t.Fatalf("enqueue other kind beside pending = %v, want ErrDedupeKindMismatch", err)
		}
		// Against a running job of another kind.
		if j, err := q.Claim(ctx, "A", nil, time.Minute); err != nil || j == nil || j.ID != id {
			t.Fatalf("claim = %+v, %v", j, err)
		}
		if _, err := q.Enqueue(ctx, "delete", nil, jobs.Dedupe(key)); !errors.Is(err, jobs.ErrDedupeKindMismatch) {
			t.Fatalf("enqueue other kind beside running = %v, want ErrDedupeKindMismatch", err)
		}
		if n := countRows(t, d, `dedupe_key = ?`, key); n != 1 {
			t.Fatalf("%d rows with key, want 1 (rejected enqueues must not insert)", n)
		}
		// The same kind still gets its follow-up.
		if nid, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key)); err != nil || nid == id {
			t.Fatalf("same-kind follow-up = %d, %v", nid, err)
		}
	})
}

func TestFoldNeverCrossesKinds(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		const key = "msg:7"
		id, _ := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key))
		if _, err := q.Claim(ctx, "A", nil, time.Minute); err != nil {
			t.Fatal(err)
		}
		// Enqueue refuses this, so plant it directly (e.g. a row written by
		// an older build) to prove the fold checks the kind itself.
		var other int64
		if err := d.QueryRowContext(ctx, d.Rebind(`INSERT INTO jobs (kind, payload_json, state, run_at, attempts, dedupe_key, created_at)
			VALUES ('delete', '{}', 'pending', ?, 0, ?, ?) RETURNING id`), micro(clk.Now()), key, micro(clk.Now())).Scan(&other); err != nil {
			t.Fatal(err)
		}
		err := q.Fail(ctx, id, "A", errors.New("rpc timeout"), clk.Now().Add(time.Hour))
		if !errors.Is(err, jobs.ErrDedupeKindMismatch) {
			t.Fatalf("Fail beside a pending job of another kind = %v, want ErrDedupeKindMismatch", err)
		}
		if r := getJob(t, q, other); r.State != jobs.StatePending || r.Attempts != 0 || r.LastError != "" ||
			!r.RunAt.Equal(micro(clk.Now())) {
			t.Fatalf("other kind's job was touched: %+v", r)
		}
		if r := getJob(t, q, id); r.State != jobs.StateRunning || r.LeaseOwner != "A" || r.Attempts != 0 {
			t.Fatalf("failing job changed: %+v", r)
		}
	})
}

// TestEnqueueTxIsAtomicWithDomainWrites: a job enqueued with EnqueueTx
// commits or rolls back with the caller's other writes, so a domain change
// and the Telegram side effect it needs can never be recorded apart.
func TestEnqueueTxIsAtomicWithDomainWrites(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		setting := func(tx *sql.Tx, key string) error {
			_, err := tx.ExecContext(ctx, d.Rebind(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '1', ?)`),
				key, micro(clk.Now()))
			return err
		}
		countSettings := func(key string) int {
			var n int
			if err := d.QueryRowContext(ctx, d.Rebind(`SELECT COUNT(*) FROM settings WHERE key = ?`), key).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}

		boom := errors.New("boom")
		var rolledBack int64
		err := d.InTx(ctx, func(tx *sql.Tx) error {
			if err := setting(tx, "rolled-back"); err != nil {
				return err
			}
			var err error
			if rolledBack, err = q.EnqueueTx(ctx, tx, "caption", map[string]int{"node": 1}, jobs.Dedupe("caption:1")); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("InTx = %v, want boom", err)
		}
		if rolledBack == 0 {
			t.Fatal("EnqueueTx returned no id inside the transaction")
		}
		if n := countSettings("rolled-back"); n != 0 {
			t.Fatalf("domain row survived rollback")
		}
		if n := countRows(t, d, `1 = 1`); n != 0 {
			t.Fatalf("%d jobs survived rollback, want 0", n)
		}

		var keyed, plain int64
		err = d.InTx(ctx, func(tx *sql.Tx) error {
			if err := setting(tx, "committed"); err != nil {
				return err
			}
			var err error
			if keyed, err = q.EnqueueTx(ctx, tx, "caption", nil, jobs.Dedupe("caption:1")); err != nil {
				return err
			}
			// Coalesces into the job enqueued earlier in the same transaction.
			again, err := q.EnqueueTx(ctx, tx, "caption", nil, jobs.Dedupe("caption:1"))
			if err != nil {
				return err
			}
			if again != keyed {
				return fmt.Errorf("second keyed enqueue got %d, want %d", again, keyed)
			}
			plain, err = q.EnqueueTx(ctx, tx, "purge", nil)
			return err
		})
		if err != nil {
			t.Fatalf("commit tx: %v", err)
		}
		if countSettings("committed") != 1 {
			t.Fatal("domain row missing after commit")
		}
		for _, id := range []int64{keyed, plain} {
			if r := getJob(t, q, id); r.State != jobs.StatePending {
				t.Fatalf("job %d after commit: %+v", id, r)
			}
		}
		if n := countRows(t, d, `1 = 1`); n != 2 {
			t.Fatalf("%d jobs after commit, want 2", n)
		}
	})
}

// TestEnqueueTxKindMismatchLeavesNoRow: EnqueueTx cannot roll back the
// caller's transaction, so a rejected enqueue must undo its own insert; a
// caller that handles the error and commits must not commit a stray job.
func TestEnqueueTxKindMismatchLeavesNoRow(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, _ := newQueue(d)
		const key = "msg:9"
		id, err := q.Enqueue(ctx, "caption", nil, jobs.Dedupe(key))
		if err != nil {
			t.Fatal(err)
		}
		if j, err := q.Claim(ctx, "A", nil, time.Minute); err != nil || j == nil || j.ID != id {
			t.Fatalf("claim = %+v, %v", j, err)
		}
		// A running job of another kind holds the key: the insert succeeds
		// and only the follow-up check rejects it.
		err = d.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := q.EnqueueTx(ctx, tx, "delete", nil, jobs.Dedupe(key)); !errors.Is(err, jobs.ErrDedupeKindMismatch) {
				return fmt.Errorf("EnqueueTx other kind = %v, want ErrDedupeKindMismatch", err)
			}
			return nil // the caller carries on and commits
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, d, `dedupe_key = ?`, key); n != 1 {
			t.Fatalf("%d rows with key after committed rejection, want 1", n)
		}
	})
}

// floodError stands in for tg.FloodWait: jobs must recognise any error
// carrying a retry delay without importing the Telegram package.
type floodError struct{ d time.Duration }

func (e floodError) Error() string             { return fmt.Sprintf("FLOOD_WAIT_%d", int(e.d.Seconds())) }
func (e floodError) RetryDelay() time.Duration { return e.d }

// TestRetryDelayErrorDoesNotConsumeAttempts: a handler that just passes up
// a (wrapped) FLOOD_WAIT error is rescheduled after the delay, with no
// attempt used, however often it happens.
func TestRetryDelayErrorDoesNotConsumeAttempts(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "caption", nil)

		calls := make(chan time.Time)
		h := func(ctx context.Context, j *jobs.Job) error {
			calls <- clk.Now()
			return fmt.Errorf("edit caption: %w", floodError{38 * time.Second})
		}
		opts := testOpts()
		opts.MaxAttempts = 2
		stop := startWorker(t, q, map[string]jobs.Handler{"caption": h}, opts)

		for i := range 4 {
			var at time.Time
			select {
			case at = <-calls:
			case <-time.After(10 * time.Second):
				t.Fatalf("handler call %d did not happen", i+1)
			}
			want := micro(at.Add(38 * time.Second))
			waitFor(t, 10*time.Second, "reschedule", func() bool {
				r := getJob(t, q, id)
				return r.State == jobs.StatePending && r.RunAt.Equal(want)
			})
			if r := getJob(t, q, id); r.Attempts != 0 || !strings.Contains(r.LastError, "FLOOD_WAIT_38") {
				t.Fatalf("after flood wait %d: attempts=%d last_error=%q; want 0 and the cause", i+1, r.Attempts, r.LastError)
			}
			if i < 3 {
				clk.Advance(38 * time.Second)
			}
		}
		stop()
	})
}

func TestPruneDonePreservesRecentAndUnsuccessfulJobs(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		q, clock := newQueue(d)
		add := func(kind string) int64 {
			t.Helper()
			id, err := q.Enqueue(ctx, kind, nil)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		claim := func(kind string) int64 {
			t.Helper()
			j, err := q.Claim(ctx, "worker", []string{kind}, time.Hour)
			if err != nil || j == nil {
				t.Fatalf("claim %s: %+v, %v", kind, j, err)
			}
			return j.ID
		}
		complete := func(kind string) {
			t.Helper()
			if err := q.Complete(ctx, claim(kind), "worker"); err != nil {
				t.Fatal(err)
			}
		}
		old := add("old")
		complete("old")
		dead := add("dead")
		if err := q.Dead(ctx, claim("dead"), "worker", errors.New("permanent failure")); err != nil {
			t.Fatal(err)
		}
		pending := add("pending")
		recent := add("recent")
		clock.Advance(48 * time.Hour)
		complete("recent")
		running := add("running")
		claim("running")

		n, err := q.PruneDone(ctx, 24*time.Hour)
		if err != nil || n != 1 {
			t.Fatalf("pruned %d jobs, error %v", n, err)
		}
		if _, err := q.Get(ctx, old); !errors.Is(err, jobs.ErrNotFound) {
			t.Fatalf("old completed job survived: %v", err)
		}
		for id, want := range map[int64]string{recent: jobs.StateDone, dead: jobs.StateDead, pending: jobs.StatePending, running: jobs.StateRunning} {
			if row := getJob(t, q, id); row.State != want {
				t.Errorf("job %d state %q, want %q", id, row.State, want)
			}
		}

		if n, err := q.PruneDead(ctx, 72*time.Hour); err != nil || n != 0 {
			t.Fatalf("pruned %d recently failed jobs, error %v", n, err)
		}
		clock.Advance(48 * time.Hour)
		if n, err := q.PruneDead(ctx, 72*time.Hour); err != nil || n != 1 {
			t.Fatalf("pruned %d failed jobs, error %v", n, err)
		}
		if _, err := q.Get(ctx, dead); !errors.Is(err, jobs.ErrNotFound) {
			t.Fatalf("old failed job survived: %v", err)
		}
		for id, want := range map[int64]string{recent: jobs.StateDone, pending: jobs.StatePending, running: jobs.StateRunning} {
			if row := getJob(t, q, id); row.State != want {
				t.Errorf("job %d state %q, want %q", id, row.State, want)
			}
		}
	})
}

// A sweep (key equal to kind) covers whatever work exists when it runs, so a
// failure that has it waiting must not delay work enqueued meanwhile.
func TestSweepRunsPromptlyForNewWork(t *testing.T) {
	for _, op := range []string{"Fail", "Retry"} {
		for _, when := range []string{"while waiting", "while running"} {
			t.Run(op+" "+when, func(t *testing.T) {
				dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
					ctx := context.Background()
					q, clk := newQueue(d)
					enqueue := func(opts ...jobs.EnqueueOpt) int64 {
						t.Helper()
						id, err := q.Enqueue(ctx, "purge", nil, append(opts, jobs.Dedupe("purge"))...)
						if err != nil {
							t.Fatal(err)
						}
						return id
					}
					first := enqueue()
					if j, err := q.Claim(ctx, "A", nil, time.Minute); err != nil || j == nil {
						t.Fatalf("claim = %+v, %v", j, err)
					}
					want := first
					if when == "while running" {
						want = enqueue()
					}
					cause := errors.New("FLOOD_WAIT_7200")
					at := clk.Now().Add(2 * time.Hour)
					var err error
					if op == "Fail" {
						err = q.Fail(ctx, first, "A", cause, at)
					} else {
						err = q.Retry(ctx, first, "A", at, cause)
					}
					if err != nil {
						t.Fatal(err)
					}
					if when == "while waiting" {
						if j, err := q.Claim(ctx, "B", nil, time.Minute); err != nil || j != nil {
							t.Fatalf("retry was due at once: %+v, %v", j, err)
						}
						// A later run time must not postpone the retry.
						if id := enqueue(jobs.At(at.Add(time.Hour))); id != first || !getJob(t, q, id).RunAt.Equal(micro(at)) {
							t.Fatalf("enqueue for later changed the retry: %+v", getJob(t, q, first))
						}
						clk.Advance(time.Second)
						if id := enqueue(); id != first {
							t.Fatalf("enqueue made job %d beside the waiting job %d", id, first)
						}
					}
					if r := getJob(t, q, want); !strings.Contains(r.LastError, "FLOOD_WAIT_7200") {
						t.Fatalf("the failure is no longer visible: %+v", r)
					}
					j, err := q.Claim(ctx, "B", nil, time.Minute)
					if err != nil || j == nil || j.ID != want {
						t.Fatalf("claim after new work = %+v, %v; want job %d now", j, err, want)
					}
					// One enqueue buys one run: the next failure waits again.
					if err := q.Fail(ctx, want, "B", cause, clk.Now().Add(time.Hour)); err != nil {
						t.Fatal(err)
					}
					if j, err := q.Claim(ctx, "C", nil, time.Minute); err != nil || j != nil {
						t.Fatalf("failed sweep ran again without new work: %+v, %v", j, err)
					}
				})
			})
		}
	}
}

// Jobs keyed per item keep their retry time: their handlers rely on it.
func TestItemJobKeepsRetryTime(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		q, clk := newQueue(d)
		id, _ := q.Enqueue(ctx, "copy", nil, jobs.Dedupe("copy:1"))
		if _, err := q.Claim(ctx, "A", nil, time.Minute); err != nil {
			t.Fatal(err)
		}
		at := clk.Now().Add(time.Hour)
		if err := q.Retry(ctx, id, "A", at, errors.New("FLOOD_WAIT_3600")); err != nil {
			t.Fatal(err)
		}
		again, err := q.Enqueue(ctx, "copy", nil, jobs.Dedupe("copy:1"))
		if err != nil || again != id || !getJob(t, q, id).RunAt.Equal(micro(at)) {
			t.Fatalf("enqueue = %d, %v; job %+v, want run_at %v", again, err, getJob(t, q, id), micro(at))
		}
	})
}

// Dies has to predict what the worker does with a handler's error.
func TestDiesMatchesTheWorker(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		q, clk := newQueue(d)
		broken := errors.New("broken")
		for name, tc := range map[string]struct {
			err   error
			state []string // after each run
		}{
			"error":       {broken, []string{"pending", "dead"}},
			"retry after": {jobs.RetryAfter{At: t0.AddDate(1, 0, 0), Cause: jobs.Permanent{Cause: broken}}, []string{"pending"}},
			"flood":       {fmt.Errorf("copy: %w", floodError{time.Minute}), []string{"pending", "pending", "pending"}},
			"permanent":   {jobs.Permanent{Cause: floodError{}}, []string{"dead"}},
			"success":     {nil, []string{"done"}},
		} {
			id, err := q.Enqueue(t.Context(), name, nil)
			if err != nil {
				t.Fatal(err)
			}
			for run, want := range tc.state {
				opts := testOpts()
				opts.MaxAttempts = 2
				dies := make(chan bool, 1)
				stop := startWorker(t, q, map[string]jobs.Handler{name: func(_ context.Context, j *jobs.Job) error {
					dies <- j.Dies(tc.err)
					return tc.err
				}}, opts)
				got := <-dies
				// Only then stop: a run that shutdown interrupts always repeats.
				waitFor(t, 10*time.Second, "the result of "+name, func() bool { return getJob(t, q, id).State != "running" })
				stop()
				if state := getJob(t, q, id).State; state != want || got != (want == "dead") {
					t.Errorf("%s, run %d: job is %s, want %s; Dies = %v", name, run+1, state, want, got)
				}
				clk.Advance(48 * time.Hour)
			}
		}
	})
}
