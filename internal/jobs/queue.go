// Package jobs is a durable, lease-based job queue stored in the metadata
// database. Every Telegram side effect (caption edits, message deletes,
// purges) runs through it, so work survives restarts, dropped connections
// and FLOOD_WAIT pauses.
//
// Delivery is at least once: a job whose worker dies (or loses its lease)
// is claimed again once the lease expires, so handlers must be idempotent.
// Every state change after a claim is fenced by the lease owner: a worker
// whose lease was taken over gets ErrLeaseLost and cannot overwrite the new
// owner's result.
//
// Dedupe keys coalesce an enqueue into a pending job of the same key only.
// A running job may already have read the state a new enqueue is about, so
// the enqueue gets a pending job of its own, and Claim never runs two jobs
// of one key at the same time: the follow-up waits until the running job
// finishes (or its lease expires).
//
// A sweep is a job whose dedupe key equals its kind: one job that covers all
// current work of the kind. A failed run says nothing about work that arrives
// later, so an enqueue brings a sweep waiting out a backoff or a pause forward
// (see Dedupe), and a failing run does not hold back a queued follow-up (see
// Retry).
//
// All timestamps come from the injected clock, never from SQL, and are
// stored in UTC truncated to microseconds (PostgreSQL's precision).
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// Job states.
const (
	StatePending = "pending" // waiting for run_at
	StateRunning = "running" // leased by lease_owner until lease_until
	StateDone    = "done"    // finished successfully
	StateDead    = "dead"    // failed permanently or ran out of attempts
)

var (
	// ErrLeaseLost is returned by lease-fenced operations when the caller
	// no longer holds the job's lease: the lease expired and another owner
	// claimed it, or the job already left the running state.
	ErrLeaseLost = errors.New("jobs: lease lost")
	// ErrNotFound is returned by Get for an unknown job id.
	ErrNotFound = errors.New("jobs: job not found")
	// ErrDedupeKindMismatch is returned when a dedupe key is already held by
	// an active job of another kind. Keys must be namespaced per kind; this
	// is a programming error, never coalesced or folded across kinds.
	ErrDedupeKindMismatch = errors.New("jobs: dedupe key already used by a job of another kind")
)

// maxErrorLen bounds the stored last_error text.
const maxErrorLen = 4096

// Job is a claimed job, as handed to a Handler.
type Job struct {
	ID        int64
	Kind      string
	Payload   json.RawMessage
	RunAt     time.Time
	Attempts  int // failed runs so far (RetryAfter does not count)
	DedupeKey string
	// MaxAttempts is the worker's limit, or 0 outside of a worker.
	MaxAttempts int
}

// JobRow is a full jobs row, for inspection and the admin UI.
type JobRow struct {
	ID         int64
	Kind       string
	Payload    json.RawMessage
	State      string
	RunAt      time.Time
	Attempts   int
	LeaseOwner string     // "" when never leased or released back to pending
	LeaseUntil *time.Time // nil unless running
	LastError  string
	DedupeKey  string
	CreatedAt  time.Time
	FinishedAt *time.Time // set when the job became done or dead
}

// ListFilter selects rows for List. Zero fields do not filter.
type ListFilter struct {
	State    string
	Kind     string
	BeforeID int64 // only ids < BeforeID (keyset pagination, newest first)
	Limit    int   // default 100, capped at 1000
}

// Queue is a job queue on a database. It is safe for concurrent use.
type Queue struct {
	db    *db.DB
	clock func() time.Time
}

// New returns a queue on d. clock supplies every timestamp the queue
// writes or compares against; nil means time.Now.
func New(d *db.DB, clock func() time.Time) *Queue {
	if clock == nil {
		clock = time.Now
	}
	return &Queue{db: d, clock: clock}
}

func (q *Queue) now() time.Time { return dbTime(q.clock()) }

func dbTime(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// EnqueueOpt customises Enqueue.
type EnqueueOpt func(*enqueueOpts)

type enqueueOpts struct {
	at    time.Time
	hasAt bool
	key   string
}

// At schedules the job to become due at t instead of now.
func At(t time.Time) EnqueueOpt {
	return func(o *enqueueOpts) { o.at, o.hasAt = t, true }
}

// Dedupe coalesces jobs by key: while a job with the same key is pending,
// Enqueue returns that job's id and inserts nothing. A running job of the
// key does not absorb the enqueue; a new pending job is created and runs
// after it.
//
// Keys must be namespaced per kind (e.g. "caption:<node id>"): a key held
// by a pending or running job of another kind makes Enqueue fail with
// ErrDedupeKindMismatch. Because coalescing discards the new payload and
// run time, keyed jobs must derive their work from current database state,
// not from the payload.
//
// The run time is not discarded for a sweep (key equal to kind): the pending
// job runs at the earlier of the two times. Its handler can therefore run
// before a RetryAfter or RetryDelayer deadline it asked for, and must itself
// leave out whatever is still paused.
func Dedupe(key string) EnqueueOpt {
	return func(o *enqueueOpts) { o.key = key }
}

// Enqueue stores a new pending job of the given kind. payload is encoded
// with encoding/json; nil stores {}. It runs in its own transaction; use
// EnqueueTx to enqueue together with other writes.
func (q *Queue) Enqueue(ctx context.Context, kind string, payload any, opts ...EnqueueOpt) (int64, error) {
	var id int64
	err := q.db.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = q.EnqueueTx(ctx, tx, kind, payload, opts...)
		return err
	})
	return id, err
}

// EnqueueTx is Enqueue inside the caller's transaction tx: the job becomes
// visible, or disappears, with the caller's other writes (e.g. a node rename
// and its caption job). The dedupe semantics are Enqueue's. On error
// EnqueueTx leaves no row of its own behind, so the caller may still commit.
// On SQLite tx must be the only transaction in use (one connection).
func (q *Queue) EnqueueTx(ctx context.Context, tx *sql.Tx, kind string, payload any, opts ...EnqueueOpt) (int64, error) {
	if kind == "" {
		return 0, errors.New("jobs: enqueue: empty kind")
	}
	var o enqueueOpts
	for _, opt := range opts {
		opt(&o)
	}
	body := []byte("{}")
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			return 0, fmt.Errorf("jobs: enqueue %s: encode payload: %w", kind, err)
		}
	}
	now := q.now()
	runAt := now
	if o.hasAt {
		runAt = dbTime(o.at)
	}

	if o.key == "" {
		var id int64
		err := tx.QueryRowContext(ctx, q.db.Rebind(
			`INSERT INTO jobs (kind, payload_json, state, run_at, attempts, created_at)
			 VALUES (?, ?, 'pending', ?, 0, ?) RETURNING id`),
			kind, string(body), runAt, now).Scan(&id)
		if err != nil {
			return 0, fmt.Errorf("jobs: enqueue %s: %w", kind, err)
		}
		return id, nil
	}

	// Insert unless a pending job holds the key, then read the holder. The
	// conflict target names the partial unique index, so a concurrent
	// enqueue of the same key waits for (PostgreSQL) or is serialised with
	// (SQLite, BEGIN IMMEDIATE) ours and then coalesces. If the holder is
	// claimed between the two statements the select finds nothing; insert
	// again.
	insert := q.db.Rebind(
		`INSERT INTO jobs (kind, payload_json, state, run_at, attempts, dedupe_key, created_at)
		 VALUES (?, ?, 'pending', ?, 0, ?, ?)
		 ON CONFLICT (dedupe_key) WHERE state = 'pending' DO NOTHING
		 RETURNING id`)
	existing := q.db.Rebind(
		`SELECT id, kind FROM jobs WHERE dedupe_key = ? AND state = 'pending'`)
	// Run after our insert, so (READ COMMITTED) it sees any job of the key
	// committed before it, including one claimed since we inserted.
	otherKind := q.db.Rebind(`SELECT EXISTS (SELECT 1 FROM jobs
		WHERE dedupe_key = ? AND state IN ('pending', 'running') AND kind <> ? AND id <> ?)`)
	id, err := func() (int64, error) {
		var id int64
		for range 10 {
			err := tx.QueryRowContext(ctx, insert, kind, string(body), runAt, o.key, now).Scan(&id)
			if err == nil {
				var clash bool
				if err := tx.QueryRowContext(ctx, otherKind, o.key, kind, id).Scan(&clash); err != nil {
					return 0, err
				}
				if clash {
					// The caller's transaction may still commit: undo our
					// insert rather than relying on a rollback.
					if _, err := tx.ExecContext(ctx, q.db.Rebind(`DELETE FROM jobs WHERE id = ?`), id); err != nil {
						return 0, errors.Join(ErrDedupeKindMismatch, err)
					}
					return 0, ErrDedupeKindMismatch
				}
				return id, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return 0, err
			}
			if o.key == kind {
				// Touch the row only to bring it forward, so transactions that
				// enqueue the same sweep do not wait for each other.
				err := tx.QueryRowContext(ctx, q.db.Rebind(`UPDATE jobs SET run_at = ?
					WHERE dedupe_key = ? AND kind = ? AND state = 'pending' AND run_at > ? RETURNING id`),
					runAt, o.key, kind, runAt).Scan(&id)
				if err == nil {
					return id, nil
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return 0, err
				}
			}
			var holderKind string
			err = tx.QueryRowContext(ctx, existing, o.key).Scan(&id, &holderKind)
			if err == nil && holderKind != kind {
				return 0, ErrDedupeKindMismatch
			}
			if err == nil {
				return id, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return 0, err
			}
		}
		return 0, errors.New("dedupe key kept changing hands")
	}()
	if err != nil {
		return 0, fmt.Errorf("jobs: enqueue %s (dedupe %q): %w", kind, o.key, err)
	}
	return id, nil
}

// advisoryLockClass namespaces the PostgreSQL advisory locks Claim takes
// per dedupe key (pg_advisory_xact_lock(class, hashtext(key))).
const advisoryLockClass = 7_310_001

// Claim leases the oldest due job to owner for lease: a pending job whose
// run_at has passed, or a running job whose lease has expired. Reclaiming
// an expired lease counts as an attempt (the earlier run never reported
// back, perhaps because it crashed the process); a first claim does not.
// A job is skipped while another job with the same dedupe key is running
// under a live lease, so jobs of one key never run concurrently. kinds
// limits the kinds considered (empty means all). It returns nil, nil when
// no job can be claimed.
func (q *Queue) Claim(ctx context.Context, owner string, kinds []string, lease time.Duration) (*Job, error) {
	if owner == "" {
		return nil, errors.New("jobs: claim: empty owner")
	}
	if lease <= 0 {
		return nil, errors.New("jobs: claim: lease must be positive")
	}
	now := q.now()
	leaseUntil := now.Add(lease)

	var kindFilter string
	candArgs := []any{now, now}
	if len(kinds) > 0 {
		kindFilter = ` AND c.kind IN (?` + strings.Repeat(`, ?`, len(kinds)-1) + `)`
		for _, k := range kinds {
			candArgs = append(candArgs, k)
		}
	}
	candArgs = append(candArgs, now)
	// Due jobs of the wanted kinds that no live running job of the same key
	// blocks (r.dedupe_key = NULL never matches, so keyless jobs pass).
	candidate := `SELECT c.id FROM jobs c
		WHERE ((c.state = 'pending' AND c.run_at <= ?) OR (c.state = 'running' AND c.lease_until <= ?))` +
		kindFilter + `
		  AND NOT EXISTS (
			SELECT 1 FROM jobs r
			WHERE r.dedupe_key = c.dedupe_key AND r.state = 'running' AND r.lease_until > ? AND r.id <> c.id)
		ORDER BY c.run_at, c.id
		LIMIT 1`
	// SET expressions see the old row, so state = 'running' means reclaim.
	const update = `UPDATE jobs SET state = 'running', lease_owner = ?, lease_until = ?,
		attempts = attempts + CASE WHEN state = 'running' THEN 1 ELSE 0 END`
	const returning = ` RETURNING id, kind, payload_json, run_at, attempts, dedupe_key`

	var (
		j       *Job
		err     error
		updArgs = []any{owner, leaseUntil}
	)
	if q.db.Dialect != db.Postgres {
		// SQLite has one writer: the single statement is atomic.
		j, err = scanJob(q.db.QueryRowContext(ctx,
			q.db.Rebind(update+` WHERE id = (`+candidate+`)`+returning), append(updArgs, candArgs...)...))
	} else {
		err = q.db.InTx(ctx, func(tx *sql.Tx) error {
			// SKIP LOCKED lets concurrent claimers pass over each other's
			// candidates; the lock is re-checked against the latest row
			// version, so a row claimed meanwhile is not picked.
			var (
				id  int64
				key sql.NullString
			)
			err := tx.QueryRowContext(ctx, q.db.Rebind(
				strings.Replace(candidate, `SELECT c.id FROM`, `SELECT c.id, c.dedupe_key FROM`, 1)+
					` FOR UPDATE OF c SKIP LOCKED`), candArgs...).Scan(&id, &key)
			if err != nil {
				return err
			}
			if key.Valid {
				// Two claimers can each pick a different job of the same key
				// from snapshots that do not show the other's claim. Serialise
				// claims per key and re-check with a fresh snapshot: whoever
				// held the lock before us has committed.
				if _, err := tx.ExecContext(ctx, q.db.Rebind(
					`SELECT pg_advisory_xact_lock(?, hashtext(?))`), advisoryLockClass, key.String); err != nil {
					return err
				}
				var blocked bool
				if err := tx.QueryRowContext(ctx, q.db.Rebind(`SELECT EXISTS (
					SELECT 1 FROM jobs WHERE dedupe_key = ? AND state = 'running' AND lease_until > ? AND id <> ?)`),
					key.String, now, id).Scan(&blocked); err != nil {
					return err
				}
				if blocked {
					return sql.ErrNoRows // lost the race; nothing claimable this round
				}
			}
			j, err = scanJob(tx.QueryRowContext(ctx,
				q.db.Rebind(update+` WHERE id = ?`+returning), append(updArgs, id)...))
			return err
		})
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("jobs: claim: %w", err)
	}
	return j, nil
}

func scanJob(row *sql.Row) (*Job, error) {
	var (
		j       Job
		payload string
		key     sql.NullString
	)
	if err := row.Scan(&j.ID, &j.Kind, &payload, &j.RunAt, &j.Attempts, &key); err != nil {
		return nil, err
	}
	j.Payload = json.RawMessage(payload)
	j.RunAt = j.RunAt.UTC()
	j.DedupeKey = key.String
	return &j, nil
}

// Heartbeat extends owner's lease on job id to now+lease. A lease that has
// already expired (lease_until <= now, the same test Claim uses) is not
// revived: Heartbeat returns ErrLeaseLost, because once expired the job may
// be reclaimed, or a same-key follow-up may have started, at any moment.
func (q *Queue) Heartbeat(ctx context.Context, id int64, owner string, lease time.Duration) error {
	now := q.now()
	return q.fencedIf(ctx, "heartbeat", id, owner,
		`UPDATE jobs SET lease_until = ?`, []any{now.Add(lease)},
		` AND lease_until > ?`, now)
}

// Complete marks owner's job id done.
func (q *Queue) Complete(ctx context.Context, id int64, owner string) error {
	return q.fenced(ctx, "complete", id, owner,
		`UPDATE jobs SET state = 'done', lease_until = NULL, finished_at = ?`, q.now())
}

// PruneDone removes successful jobs that finished before the retention window
// in bounded batches so large backlogs do not hold long write locks.
func (q *Queue) PruneDone(ctx context.Context, olderThan time.Duration) (int64, error) {
	return q.prune(ctx, StateDone, olderThan)
}

// PruneDead removes failed jobs like PruneDone. Keep them long enough for an
// administrator to see the failure.
func (q *Queue) PruneDead(ctx context.Context, olderThan time.Duration) (int64, error) {
	return q.prune(ctx, StateDead, olderThan)
}

func (q *Queue) prune(ctx context.Context, state string, olderThan time.Duration) (int64, error) {
	cutoff := q.now().Add(-olderThan)
	const batchSize = 1000
	var total int64
	for {
		result, err := q.db.ExecContext(ctx, q.db.Rebind(`DELETE FROM jobs WHERE id IN (
			SELECT id FROM jobs WHERE state = ? AND finished_at IS NOT NULL AND finished_at < ? LIMIT ?
		)`), state, cutoff, batchSize)
		if err != nil {
			return total, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < batchSize {
			return total, nil
		}
	}
}

// Fail records a failed run of owner's job id: attempts is incremented,
// cause stored in last_error and the job rescheduled as pending at retryAt.
// Deciding when a job has failed too often is the caller's business (see
// Dead). If a pending job with the same dedupe key exists, the retry folds
// into it instead (see Retry).
func (q *Queue) Fail(ctx context.Context, id int64, owner string, cause error, retryAt time.Time) error {
	return q.release(ctx, "fail", id, owner, retryAt, cause, true)
}

// Retry reschedules owner's job id as pending at the given time without
// counting an attempt (FLOOD_WAIT, shutdown). cause is stored in last_error.
//
// If a pending job with the same dedupe key was enqueued meanwhile, the two
// cannot both be pending; the pending one already covers the work, so it
// absorbs the retry instead: its run_at becomes the later of the two, its
// attempts the higher, its last_error cause. A pending sweep keeps its own
// run_at: it may cover work this run never saw. This job is then marked done
// with a "superseded" last_error. Folding never crosses kinds: a pending
// job of the key with another kind yields ErrDedupeKindMismatch.
func (q *Queue) Retry(ctx context.Context, id int64, owner string, at time.Time, cause error) error {
	return q.release(ctx, "retry", id, owner, at, cause, false)
}

func (q *Queue) release(ctx context.Context, op string, id int64, owner string, at time.Time, cause error, countAttempt bool) error {
	at, now, text := dbTime(at), q.now(), errText(cause)
	inc := 0
	if countAttempt {
		inc = 1
	}
	lockRow := ""
	if q.db.Dialect == db.Postgres {
		lockRow = ` FOR UPDATE`
	}
	var err error
	// A concurrent enqueue can insert the pending duplicate after we looked
	// for it (PostgreSQL); the unique index then rejects our update and the
	// next try folds into the new job.
	for range 5 {
		err = q.db.InTx(ctx, func(tx *sql.Tx) error {
			var (
				key      sql.NullString
				kind     string
				attempts int
			)
			err := tx.QueryRowContext(ctx, q.db.Rebind(
				`SELECT dedupe_key, kind, attempts FROM jobs WHERE id = ? AND state = 'running' AND lease_owner = ?`+lockRow),
				id, owner).Scan(&key, &kind, &attempts)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLeaseLost
			}
			if err != nil {
				return err
			}
			attempts += inc
			if key.Valid {
				pendingAt := at
				if key.String == kind {
					pendingAt = time.Time{} // a sweep's follow-up keeps its time
				}
				var pending int64
				err := tx.QueryRowContext(ctx, q.db.Rebind(`UPDATE jobs SET
					run_at = CASE WHEN run_at < ? THEN ? ELSE run_at END,
					attempts = CASE WHEN attempts < ? THEN ? ELSE attempts END,
					last_error = ?
					WHERE dedupe_key = ? AND kind = ? AND state = 'pending' RETURNING id`),
					pendingAt, pendingAt, attempts, attempts, text, key.String, kind).Scan(&pending)
				if err == nil {
					note := fmt.Sprintf("superseded by pending job %d", pending)
					if cause != nil {
						note += ": " + cause.Error()
					}
					_, err = tx.ExecContext(ctx, q.db.Rebind(`UPDATE jobs SET state = 'done', attempts = ?,
						last_error = ?, lease_until = NULL, finished_at = ? WHERE id = ?`),
						attempts, errText(errors.New(note)), now, id)
					return err
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				// Never fold across kinds. Enqueue refuses to create such a
				// pair; if one exists anyway, report it rather than retry
				// into the unique index.
				var clash bool
				if err := tx.QueryRowContext(ctx, q.db.Rebind(`SELECT EXISTS (SELECT 1 FROM jobs
					WHERE dedupe_key = ? AND state = 'pending' AND kind <> ?)`), key.String, kind).Scan(&clash); err != nil {
					return err
				}
				if clash {
					return ErrDedupeKindMismatch
				}
			}
			_, err = tx.ExecContext(ctx, q.db.Rebind(`UPDATE jobs SET state = 'pending', attempts = ?, run_at = ?,
				last_error = ?, lease_owner = NULL, lease_until = NULL WHERE id = ?`),
				attempts, at, text, id)
			return err
		})
		if !isUniqueViolation(err) {
			break
		}
	}
	if errors.Is(err, ErrLeaseLost) {
		return fmt.Errorf("jobs: %s job %d as %q: %w", op, id, owner, ErrLeaseLost)
	}
	if err != nil {
		return fmt.Errorf("jobs: %s job %d: %w", op, id, err)
	}
	return nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// Dead records a final failed run of owner's job id: attempts is
// incremented and the job is never run again. Its dedupe key is released.
func (q *Queue) Dead(ctx context.Context, id int64, owner string, cause error) error {
	return q.kill(ctx, id, owner, cause, true)
}

// kill marks owner's job id dead, counting a failed run if countAttempt.
func (q *Queue) kill(ctx context.Context, id int64, owner string, cause error, countAttempt bool) error {
	inc := 0
	if countAttempt {
		inc = 1
	}
	return q.fenced(ctx, "dead", id, owner,
		`UPDATE jobs SET state = 'dead', attempts = attempts + ?, last_error = ?, lease_until = NULL, finished_at = ?`,
		inc, errText(cause), q.now())
}

// fenced runs "<update> WHERE id = ? AND state = 'running' AND
// lease_owner = ?" and maps "no row changed" to ErrLeaseLost.
func (q *Queue) fenced(ctx context.Context, op string, id int64, owner, update string, args ...any) error {
	return q.fencedIf(ctx, op, id, owner, update, args, "")
}

// fencedIf is fenced with an extra condition (starting with " AND")
// appended to the WHERE clause.
func (q *Queue) fencedIf(ctx context.Context, op string, id int64, owner, update string, setArgs []any,
	cond string, condArgs ...any) error {
	args := append(append(setArgs, id, owner), condArgs...)
	res, err := q.db.ExecContext(ctx,
		q.db.Rebind(update+` WHERE id = ? AND state = 'running' AND lease_owner = ?`+cond), args...)
	if err != nil {
		return fmt.Errorf("jobs: %s job %d: %w", op, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("jobs: %s job %d: %w", op, id, err)
	}
	if n == 0 {
		return fmt.Errorf("jobs: %s job %d as %q: %w", op, id, owner, ErrLeaseLost)
	}
	return nil
}

// errText renders err for last_error: NULL for nil, otherwise valid UTF-8
// without NUL bytes (PostgreSQL TEXT rejects both) and at most maxErrorLen
// bytes.
func errText(err error) any {
	if err == nil {
		return nil
	}
	s := strings.ToValidUTF8(err.Error(), "�")
	s = strings.ReplaceAll(s, "\x00", "�")
	if len(s) > maxErrorLen {
		cut := maxErrorLen
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

const rowColumns = `id, kind, payload_json, state, run_at, attempts, lease_owner, lease_until,
	last_error, dedupe_key, created_at, finished_at`

func scanRow(sc interface{ Scan(...any) error }) (JobRow, error) {
	var (
		r                      JobRow
		payload                string
		owner, lastErr, dedupe sql.NullString
		leaseUntil, finishedAt sql.NullTime
	)
	err := sc.Scan(&r.ID, &r.Kind, &payload, &r.State, &r.RunAt, &r.Attempts, &owner, &leaseUntil,
		&lastErr, &dedupe, &r.CreatedAt, &finishedAt)
	if err != nil {
		return JobRow{}, err
	}
	r.Payload = json.RawMessage(payload)
	r.RunAt = r.RunAt.UTC()
	r.CreatedAt = r.CreatedAt.UTC()
	r.LeaseOwner, r.LastError, r.DedupeKey = owner.String, lastErr.String, dedupe.String
	if leaseUntil.Valid {
		t := leaseUntil.Time.UTC()
		r.LeaseUntil = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		r.FinishedAt = &t
	}
	return r, nil
}

// Get returns job id, or ErrNotFound.
func (q *Queue) Get(ctx context.Context, id int64) (*JobRow, error) {
	r, err := scanRow(q.db.QueryRowContext(ctx,
		q.db.Rebind(`SELECT `+rowColumns+` FROM jobs WHERE id = ?`), id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("jobs: get %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("jobs: get %d: %w", id, err)
	}
	return &r, nil
}

// List returns jobs matching f, newest (highest id) first.
func (q *Queue) List(ctx context.Context, f ListFilter) ([]JobRow, error) {
	var (
		conds []string
		args  []any
	)
	if f.State != "" {
		conds, args = append(conds, `state = ?`), append(args, f.State)
	}
	if f.Kind != "" {
		conds, args = append(conds, `kind = ?`), append(args, f.Kind)
	}
	if f.BeforeID > 0 {
		conds, args = append(conds, `id < ?`), append(args, f.BeforeID)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	query := `SELECT ` + rowColumns + ` FROM jobs`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := q.db.QueryContext(ctx, q.db.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("jobs: list: %w", err)
	}
	defer rows.Close()
	var out []JobRow
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, fmt.Errorf("jobs: list: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("jobs: list: %w", err)
	}
	return out, nil
}
