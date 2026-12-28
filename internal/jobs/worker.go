package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Handler runs one job. It should return promptly once ctx is cancelled:
// on shutdown, or when the worker loses the job's lease. Handlers must be
// idempotent: delivery is at least once, and if the database is unreachable
// for longer than the lease, another worker may start the same job before
// this run is cancelled.
//
// The returned error decides what happens next: nil completes the job,
// RetryAfter reschedules it without counting an attempt, Permanent kills
// it, an error carrying a retry delay (see RetryDelayer; e.g. a wrapped
// tg.FloodWait) reschedules it after that delay without counting an
// attempt, and any other error (or a panic) is a failed attempt retried
// after WorkerOpts.Backoff until MaxAttempts is reached. The checks use
// errors.As in that order.
type Handler func(ctx context.Context, j *Job) error

// RetryAfter asks for the job to run again at At without counting an
// attempt. Handlers return it for Telegram FLOOD_WAIT.
type RetryAfter struct {
	At    time.Time
	Cause error
}

func (r RetryAfter) Error() string {
	msg := "retry after " + r.At.UTC().Format(time.RFC3339)
	if r.Cause != nil {
		msg += ": " + r.Cause.Error()
	}
	return msg
}

func (r RetryAfter) Unwrap() error { return r.Cause }

// RetryDelayer is implemented by errors that say how long to wait before
// trying again, such as Telegram's FLOOD_WAIT (tg.FloodWait). A handler
// error that wraps one is treated like RetryAfter{At: now + RetryDelay()}.
type RetryDelayer interface {
	RetryDelay() time.Duration
}

// Permanent marks a failure that retrying cannot fix; the job goes dead.
type Permanent struct{ Cause error }

func (p Permanent) Error() string {
	if p.Cause == nil {
		return "permanent failure"
	}
	return "permanent failure: " + p.Cause.Error()
}

func (p Permanent) Unwrap() error { return p.Cause }

// Dies reports whether the job goes dead if this run returns err, so that a
// handler can clean up what no later run will. A run cancelled by shutdown or a
// lost lease is repeated whatever it returns: check the context first.
func (j *Job) Dies(err error) bool {
	var (
		permanent    Permanent
		permanentPtr *Permanent
		delayed      RetryDelayer
	)
	switch {
	case err == nil, errors.As(err, new(RetryAfter)), errors.As(err, new(*RetryAfter)):
		return false
	case errors.As(err, &permanent), errors.As(err, &permanentPtr):
		return true
	case errors.As(err, &delayed):
		return false
	}
	return j.MaxAttempts > 0 && j.Attempts+1 >= j.MaxAttempts
}

// WorkerOpts configures Run. Zero fields take the defaults noted.
type WorkerOpts struct {
	Concurrency  int           // handlers running at once; default 1
	Lease        time.Duration // lease per claim, renewed every Lease/3; default 1m
	PollInterval time.Duration // idle wait between claims; default 1s
	// MaxAttempts is the number of failed runs (including runs abandoned
	// by an expired lease) after which a job goes dead; default 10.
	MaxAttempts int
	// Backoff returns the delay before retrying after the attempt-th
	// failure (1-based); default 5s doubling up to 1h.
	Backoff func(attempt int) time.Duration
	Logger  *slog.Logger // default slog.Default()
}

func (o WorkerOpts) withDefaults() WorkerOpts {
	if o.Concurrency <= 0 {
		o.Concurrency = 1
	}
	if o.Lease <= 0 {
		o.Lease = time.Minute
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 10
	}
	if o.Backoff == nil {
		o.Backoff = defaultBackoff
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

func defaultBackoff(attempt int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < attempt && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}

// finishTimeout bounds the database write that records a handler's result.
// It runs on a context detached from Run's, so results of handlers that
// finish during shutdown are still recorded.
const finishTimeout = 30 * time.Second

// Run claims and runs jobs of the kinds in handlers with opts.Concurrency
// handlers at a time. It blocks until ctx is cancelled, then cancels the
// in-flight handlers' contexts, waits for them to return, records their
// results and returns. A handler interrupted by shutdown is rescheduled
// without counting an attempt.
func Run(ctx context.Context, q *Queue, handlers map[string]Handler, opts WorkerOpts) {
	w := &worker{q: q, handlers: handlers, opts: opts.withDefaults(), id: workerID()}
	for k := range handlers {
		w.kinds = append(w.kinds, k)
	}
	slices.Sort(w.kinds)
	if len(w.kinds) == 0 {
		w.opts.Logger.Warn("jobs: worker has no handlers; idling")
		<-ctx.Done()
		return
	}
	var wg sync.WaitGroup
	for range w.opts.Concurrency {
		wg.Go(func() { w.loop(ctx) })
	}
	wg.Wait()
}

type worker struct {
	q        *Queue
	handlers map[string]Handler
	kinds    []string
	opts     WorkerOpts
	id       string
	seq      atomic.Uint64
}

// workerID names this worker instance in lease_owner for the admin UI.
func workerID() string {
	host, _ := os.Hostname()
	var b [4]byte
	_, _ = rand.Read(b[:])
	return host + ":" + strconv.Itoa(os.Getpid()) + ":" + hex.EncodeToString(b[:])
}

func (w *worker) loop(ctx context.Context) {
	for ctx.Err() == nil {
		// A fresh owner per claim fences every result to that claim: a
		// stale run of the same job can never pass as a later one.
		owner := w.id + "#" + strconv.FormatUint(w.seq.Add(1), 10)
		j, err := w.q.Claim(ctx, owner, w.kinds, w.opts.Lease)
		if err != nil && ctx.Err() == nil {
			w.opts.Logger.Error("jobs: claim failed", "err", err)
		}
		if j == nil {
			sleep(ctx, w.opts.PollInterval)
			continue
		}
		w.process(ctx, j, owner)
	}
}

// errAbandoned is recorded for a job claimed with no attempts left, which
// happens when runs that never reported back (expired leases) used them up.
var errAbandoned = errors.New("attempts exhausted")

func (w *worker) process(runCtx context.Context, j *Job, owner string) {
	if j.Attempts >= w.opts.MaxAttempts {
		// Reclaims count attempts: earlier runs keep dying (crashing the
		// process, say). Do not run it again.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), finishTimeout)
		defer cancel()
		w.opts.Logger.Warn("jobs: giving up", "job", j.ID, "kind", j.Kind, "attempts", j.Attempts, "err", errAbandoned)
		if err := w.q.kill(ctx, j.ID, owner, errAbandoned, false); err != nil {
			w.opts.Logger.Error("jobs: recording result failed", "job", j.ID, "kind", j.Kind, "err", err)
		}
		return
	}
	j.MaxAttempts = w.opts.MaxAttempts
	hctx, cancel := context.WithCancelCause(runCtx)
	defer cancel(nil)
	var lost atomic.Bool
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		w.heartbeat(hctx, j, owner, func() {
			lost.Store(true)
			cancel(ErrLeaseLost)
		})
	}()

	err := w.call(hctx, j)
	cancel(nil)
	<-hbDone
	w.finish(runCtx, j, owner, err, lost.Load())
}

// heartbeat renews the lease every Lease/3 until ctx is done, calling
// onLost and returning if the lease turns out to be gone.
func (w *worker) heartbeat(ctx context.Context, j *Job, owner string, onLost func()) {
	t := time.NewTicker(max(w.opts.Lease/3, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := w.q.Heartbeat(ctx, j.ID, owner, w.opts.Lease)
		switch {
		case err == nil:
		case errors.Is(err, ErrLeaseLost):
			w.opts.Logger.Warn("jobs: lease lost; cancelling handler", "job", j.ID, "kind", j.Kind, "owner", owner)
			onLost()
			return
		case ctx.Err() != nil:
			return
		default:
			w.opts.Logger.Warn("jobs: heartbeat failed", "job", j.ID, "kind", j.Kind, "err", err)
		}
	}
}

// call runs the handler, turning a panic into an error.
func (w *worker) call(ctx context.Context, j *Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			w.opts.Logger.Error("jobs: handler panicked", "job", j.ID, "kind", j.Kind,
				"panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	h := w.handlers[j.Kind]
	if h == nil { // unreachable: Claim only returns kinds with handlers
		return Permanent{Cause: fmt.Errorf("no handler for kind %q", j.Kind)}
	}
	return h(ctx, j)
}

// finish records the handler's result.
func (w *worker) finish(runCtx context.Context, j *Job, owner string, herr error, leaseLost bool) {
	log := w.opts.Logger.With("job", j.ID, "kind", j.Kind)
	if leaseLost {
		log.Warn("jobs: result discarded after lease loss", "err", herr)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), finishTimeout)
	defer cancel()

	var (
		ra  RetryAfter
		rap *RetryAfter
		pe  Permanent
		pep *Permanent
		rd  RetryDelayer
		err error
	)
	switch {
	case herr == nil:
		err = w.q.Complete(ctx, j.ID, owner)
	case errors.As(herr, &ra) || errors.As(herr, &rap):
		if rap != nil {
			ra = *rap
		}
		at := ra.At
		if at.IsZero() {
			at = w.q.clock()
		}
		err = w.q.Retry(ctx, j.ID, owner, at, herr)
	case errors.As(herr, &pe) || errors.As(herr, &pep):
		log.Warn("jobs: permanent failure", "err", herr)
		err = w.q.Dead(ctx, j.ID, owner, herr)
	case errors.As(herr, &rd):
		err = w.q.Retry(ctx, j.ID, owner, w.q.clock().Add(max(rd.RetryDelay(), 0)), herr)
	case runCtx.Err() != nil:
		// Interrupted by shutdown: not the job's fault, run it again soon.
		err = w.q.Retry(ctx, j.ID, owner, w.q.clock(), fmt.Errorf("interrupted by shutdown: %w", herr))
	default:
		attempt := j.Attempts + 1
		if attempt >= w.opts.MaxAttempts {
			log.Warn("jobs: giving up", "attempts", attempt, "err", herr)
			err = w.q.Dead(ctx, j.ID, owner, herr)
		} else {
			log.Info("jobs: attempt failed", "attempt", attempt, "err", herr)
			err = w.q.Fail(ctx, j.ID, owner, herr, w.q.clock().Add(w.opts.Backoff(attempt)))
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrLeaseLost):
		log.Warn("jobs: result discarded after lease loss", "err", herr)
	default:
		// The job stays running; it is reclaimed once its lease expires.
		log.Error("jobs: recording result failed", "err", err, "result", herr)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
