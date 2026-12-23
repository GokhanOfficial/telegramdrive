package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// A channel that never recovers leaves one visible, retrying job behind, not
// a dead job for every schedule.
func TestMaintenanceOfBrokenChannelNeverGoesDead(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		d := newMaintenanceDrive(t, database)
		d.file(1, nil, 100)
		d.fault.setFault(failChannels(tg.ErrForbidden, 100))
		id, err := d.jobs.Enqueue(t.Context(), captionJob, nil, jobs.Dedupe(captionJob))
		if err != nil {
			t.Fatal(err)
		}
		runs := make(chan struct{})
		handler := maintain(captionJob, func(ctx context.Context, j *jobs.Job) error {
			select {
			case runs <- struct{}{}:
			case <-ctx.Done():
			}
			return d.syncCaptions(ctx, j)
		})
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			jobs.Run(ctx, d.jobs, map[string]jobs.Handler{captionJob: handler},
				jobs.WorkerOpts{PollInterval: 5 * time.Millisecond, Backoff: func(int) time.Duration { return time.Hour }})
		}()
		defer func() { cancel(); <-stopped }()
		var job *jobs.JobRow
		for run := range 14 { // more than the queue's attempts
			select {
			case <-runs:
			case <-time.After(10 * time.Second):
				t.Fatalf("run %d did not start", run+1)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if job, err = d.jobs.Get(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				if job.State == jobs.StatePending {
					break
				}
				if job.State == jobs.StateDead || time.Now().After(deadline) {
					t.Fatalf("after run %d: %+v", run+1, job)
				}
			}
			if job.LastError == "" || !job.RunAt.After(time.Now()) {
				t.Fatalf("after run %d: %+v, want a visible error and a later retry", run+1, job)
			}
			// The schedule finds the same job again and brings it forward.
			if again, err := d.jobs.Enqueue(t.Context(), captionJob, nil, jobs.Dedupe(captionJob)); err != nil || again != id {
				t.Fatalf("schedule enqueued job %d, %v; want %d", again, err, id)
			}
		}
	})
}

func TestMaintainKeepsQueueDecisions(t *testing.T) {
	run := func(attempts int, result error) error {
		return maintain(captionJob, func(context.Context, *jobs.Job) error { return result })(t.Context(), &jobs.Job{Attempts: attempts})
	}
	plain := errors.New("rpc timeout")
	if err := run(0, plain); err != plain {
		t.Fatalf("first failure = %v, want the queue's own backoff", err)
	}
	var permanent jobs.Permanent
	var after jobs.RetryAfter
	if err := run(quickRetries, jobs.Permanent{Cause: plain}); !errors.As(err, &permanent) || errors.As(err, &after) {
		t.Fatalf("permanent failure became %v", err)
	}
	if err := run(quickRetries, tg.FloodWait{Seconds: 3600}); errors.As(err, &after) {
		t.Fatalf("flood wait became %v", err)
	}
	if err := run(quickRetries, nil); err != nil {
		t.Fatal(err)
	}
}
