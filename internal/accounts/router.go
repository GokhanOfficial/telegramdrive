package accounts

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/plan"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// ErrNoAccount is returned by Pick when no account can take the upload now.
// RetryAt is the earliest instant one might: the end of a pause, the next
// UTC midnight (quota reset), or ReservationRetry from now when only other
// in-flight uploads' reservations stand in the way. It is zero when waiting
// cannot help (no enabled account of the class, or the part exceeds every
// daily quota), which callers treat as a configuration error.
type ErrNoAccount struct{ RetryAt time.Time }

func (e ErrNoAccount) Error() string {
	if e.RetryAt.IsZero() {
		return "accounts: no account can upload this part"
	}
	return "accounts: no account available until " + e.RetryAt.Format(time.RFC3339Nano)
}

// ReservationRetry is the RetryAt offset Pick reports when an account is
// blocked only by in-flight reservations: they settle when those uploads
// finish, long before the quota resets.
const ReservationRetry = 30 * time.Second

// recentWindow is how long a routed part counts against its account when
// accounts are otherwise equal. Telegram lets a bot post about 20 messages a
// minute (docs/telegram-limits.md).
const recentWindow = time.Minute

// Router picks the account for each part upload. It is safe for concurrent
// use by several upload streams: Pick reserves the part's bytes against
// the account's remaining quota, so concurrent picks never overbook an
// account. Each Reservation must be settled with CommitWith (the
// part is routed) or Release (it is not); settling is idempotent, so a deferred
// Release after a CommitWith is safe.
//
// Reservations live in memory: they are only coherent for Picks made
// through one Router, so a process must share a single Router.
type Router struct {
	st    *Store
	clock func() time.Time

	mu       sync.Mutex
	reserved map[int64]int64       // account id -> bytes picked but not yet committed or released
	recent   map[int64][]time.Time // account id -> commits within recentWindow, oldest first
}

// NewRouter returns a router over the accounts in st. clock supplies the
// current time for pauses and quota days; nil means time.Now.
func NewRouter(st *Store, clock func() time.Time) *Router {
	if clock == nil {
		clock = time.Now
	}
	return &Router{st: st, clock: clock, reserved: make(map[int64]int64), recent: make(map[int64][]time.Time)}
}

// Reservation is a part upload's claim on an account's quota, returned by
// Pick. Copies share the claim. The zero Reservation holds nothing.
type Reservation struct {
	Account Account
	Bytes   int64 // stored bytes reserved
	res     *reservation
}

type reservation struct {
	r       *Router
	mu      sync.Mutex // serialises CommitWith and Release of this reservation
	settled bool
}

// CommitWith checks and charges quota in the same transaction as caller
// metadata, before the caller sends any bytes, and drops the reservation. If
// that fails the reservation is kept and the error returned; call CommitWith
// again or Release. Once the reservation is settled (committed or released),
// CommitWith does nothing and returns nil.
func (x Reservation) CommitWith(ctx context.Context, update func(*sql.Tx) error) error {
	if x.res == nil {
		return nil
	}
	x.res.mu.Lock()
	defer x.res.mu.Unlock()
	if x.res.settled {
		return nil
	}
	// Record before dropping the reservation: in between, a Pick counts the
	// bytes twice, which is safe; the other order could overbook.
	store := x.res.r.st
	if err := store.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := update(tx); err != nil {
			return err
		}
		return store.chargeUpload(ctx, tx, x.Account.ID, x.Bytes)
	}); err != nil {
		return err
	}
	x.res.settled = true
	x.res.r.committed(x.Account.ID)
	x.res.r.release(x.Account.ID, x.Bytes)
	return nil
}

// Release drops the reservation of an upload that will not be recorded (it
// failed or was abandoned). It does nothing once the reservation is
// settled.
func (x Reservation) Release() {
	if x.res == nil {
		return
	}
	x.res.mu.Lock()
	defer x.res.mu.Unlock()
	if x.res.settled {
		return
	}
	x.res.settled = true
	x.res.r.release(x.Account.ID, x.Bytes)
}

// Pick chooses an account for a part whose STORED (uploaded, encryption
// overhead included) size is bytes and reserves that much of its quota;
// daily quotas count stored bytes. Eligible accounts are enabled, not
// paused and have at least bytes of today's quota left after reservations.
//
// ClassBot prefers bots and falls back to Premium user sessions when no bot
// is eligible; ClassPremium uses Premium user sessions only; ClassAny
// prefers Premium sessions and falls back to bots. Within a preference
// group the account with the fewest parts committed in the last minute wins,
// then the one with the most remaining quota (lowest id on ties).
// Non-Premium user sessions are never picked. When nothing is eligible Pick
// returns ErrNoAccount.
func (r *Router) Pick(ctx context.Context, class plan.Class, bytes int64) (Reservation, error) {
	return r.PickEligible(ctx, class, bytes, nil)
}

// PickEligible is Pick among the accounts in active, which maps the accounts
// that can take the part to how many parts each is sending now. Within a
// preference group the least busy account wins before recent parts and
// remaining quota decide: an account sends no faster with several parts than
// with one. A nil map considers every account.
func (r *Router) PickEligible(ctx context.Context, class plan.Class, bytes int64, active map[int64]int) (Reservation, error) {
	if bytes < 0 {
		return Reservation{}, fmt.Errorf("accounts: pick: negative size %d", bytes)
	}
	if class != plan.ClassBot && class != plan.ClassPremium && class != plan.ClassAny {
		return Reservation{}, fmt.Errorf("accounts: pick: unknown class %d", class)
	}
	now := dbTime(r.clock())

	// The lock spans the read so that the usage and reservations we compare
	// against are consistent: CommitWith records usage before it drops the
	// reservation, so a Pick may count an upload twice (conservative) but
	// never miss it.
	r.mu.Lock()
	defer r.mu.Unlock()
	list, err := r.st.listAt(ctx, now)
	if err != nil {
		return Reservation{}, err
	}

	var (
		best          *AccountStatus
		bestRank      int
		bestBusy      int
		bestRecent    int
		bestRemaining int64
		retryAt       time.Time
	)
	for i := range list {
		a := &list[i]
		rank, ok := classRank(class, a)
		if !ok || !a.Enabled {
			continue
		}
		busy, eligible := active[a.ID]
		if active != nil && !eligible {
			continue
		}
		remaining := a.DailyQuota - a.UsedToday - r.reserved[a.ID]
		paused := a.PausedUntil.After(now)
		if !paused && remaining >= bytes {
			recent := len(r.recentCommits(a.ID))
			if best == nil || cmp.Or(cmp.Compare(rank, bestRank), cmp.Compare(busy, bestBusy),
				cmp.Compare(recent, bestRecent), cmp.Compare(bestRemaining, remaining)) < 0 {
				best, bestRank, bestBusy, bestRecent, bestRemaining = a, rank, busy, recent, remaining
			}
			continue
		}
		if bytes > a.DailyQuota {
			continue // never fits, waiting does not help
		}
		at := now
		if paused {
			at = a.PausedUntil
		}
		switch {
		case a.DailyQuota-a.UsedToday < bytes:
			at = later(at, nextUTCMidnight(now))
		case remaining < bytes:
			// Only in-flight reservations block it.
			at = later(at, now.Add(ReservationRetry))
		}
		if retryAt.IsZero() || at.Before(retryAt) {
			retryAt = at
		}
	}
	if best == nil {
		return Reservation{}, ErrNoAccount{RetryAt: retryAt}
	}
	r.reserved[best.ID] += bytes
	return Reservation{Account: best.Account, Bytes: bytes, res: &reservation{r: r}}, nil
}

// classRank reports whether a may serve class and its preference (lower is
// preferred).
func classRank(class plan.Class, a *AccountStatus) (int, bool) {
	premium := a.Kind == KindUser && a.Premium
	bot := a.Kind == KindBot
	switch class {
	case plan.ClassBot:
		if bot {
			return 0, true
		}
		return 1, premium
	case plan.ClassPremium:
		return 0, premium
	case plan.ClassAny:
		if premium {
			return 0, true
		}
		return 1, bot
	}
	return 0, false
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func nextUTCMidnight(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
}

// recentCommits drops the commits of account id that left the window and
// returns the others. The caller holds r.mu.
func (r *Router) recentCommits(id int64) []time.Time {
	start := r.clock().Add(-recentWindow)
	commits := r.recent[id]
	for len(commits) > 0 && !commits[0].After(start) {
		commits = commits[1:]
	}
	if len(commits) == 0 {
		delete(r.recent, id)
	} else {
		r.recent[id] = commits
	}
	return commits
}

func (r *Router) committed(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recent[id] = append(r.recentCommits(id), r.clock())
}

func (r *Router) release(id, bytes int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	left := r.reserved[id] - bytes
	if left <= 0 {
		delete(r.reserved, id)
		return
	}
	r.reserved[id] = left
}

// Report records the outcome of a Telegram call made with account id. A
// tg.FloodWait (possibly wrapped) pauses that account, and only it, for the
// requested seconds. Revoked authorization takes the account out of
// rotation. Other errors update the last error, and nil clears it.
func (r *Router) Report(ctx context.Context, id int64, err error) error {
	if err == nil {
		return r.st.SetLastError(ctx, id, "")
	}
	if errors.Is(err, tg.ErrAuthRevoked) {
		return r.st.update(ctx, "revoke", id, `UPDATE accounts SET enabled = FALSE, last_error = ? WHERE id = ?`,
			clipError(err.Error()), id)
	}
	var fw tg.FloodWait
	if errors.As(err, &fw) {
		until := dbTime(r.clock()).Add(time.Duration(fw.Seconds) * time.Second)
		return r.st.Pause(ctx, id, until, err.Error())
	}
	return r.st.SetLastError(ctx, id, err.Error())
}
