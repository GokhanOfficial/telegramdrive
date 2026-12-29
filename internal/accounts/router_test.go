package accounts_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/plan"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const gb = int64(1_000_000_000)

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

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func micro(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

type env struct {
	d   *db.DB
	st  *accounts.Store
	r   *accounts.Router
	clk *fakeClock
}

func newEnv(d *db.DB) *env {
	clk := &fakeClock{t: t0}
	st := accounts.NewStore(d, clk.Now)
	return &env{d: d, st: st, r: accounts.NewRouter(st, clk.Now), clk: clk}
}

func (e *env) add(t *testing.T, a accounts.Account) int64 {
	t.Helper()
	id, err := e.st.Add(context.Background(), a, []byte("session"))
	if err != nil {
		t.Fatalf("add %+v: %v", a, err)
	}
	return id
}

func (e *env) bot(t *testing.T, label string) int64 {
	t.Helper()
	return e.add(t, accounts.Account{Kind: "bot", Label: label, Enabled: true})
}

func (e *env) premium(t *testing.T, label string) int64 {
	t.Helper()
	return e.add(t, accounts.Account{Kind: "user", Label: label, Premium: true, Enabled: true})
}

func (e *env) record(t *testing.T, id, bytes int64) {
	t.Helper()
	_, err := e.d.ExecContext(t.Context(), e.d.Rebind(`INSERT INTO account_usage (account_id, day, bytes_uploaded, requests)
		VALUES (?, ?, ?, 1) ON CONFLICT (account_id, day) DO UPDATE SET
		bytes_uploaded = account_usage.bytes_uploaded + excluded.bytes_uploaded, requests = account_usage.requests + 1`),
		id, e.clk.Now().UTC().Format(time.DateOnly), bytes)
	if err != nil {
		t.Fatalf("record upload %d: %v", id, err)
	}
}

func (e *env) setEnabled(t *testing.T, id int64, enabled bool) {
	t.Helper()
	if _, err := e.d.ExecContext(t.Context(), e.d.Rebind("UPDATE accounts SET enabled = ? WHERE id = ?"), enabled, id); err != nil {
		t.Fatal(err)
	}
}

// commit settles a reservation without caller metadata.
func commit(ctx context.Context, res accounts.Reservation) error {
	return res.CommitWith(ctx, func(*sql.Tx) error { return nil })
}

// pick picks and immediately releases, so the reservation does not
// influence later picks.
func (e *env) pick(t *testing.T, class plan.Class, bytes int64) int64 {
	t.Helper()
	res, err := e.r.Pick(context.Background(), class, bytes)
	if err != nil {
		t.Fatalf("pick class %d, %d bytes: %v", class, bytes, err)
	}
	res.Release()
	return res.Account.ID
}

func (e *env) noAccount(t *testing.T, class plan.Class, bytes int64) accounts.ErrNoAccount {
	t.Helper()
	res, err := e.r.Pick(context.Background(), class, bytes)
	var na accounts.ErrNoAccount
	if !errors.As(err, &na) {
		t.Fatalf("pick class %d, %d bytes: got account %d, err %v; want ErrNoAccount", class, bytes, res.Account.ID, err)
	}
	return na
}

func (e *env) status(t *testing.T, id int64) accounts.AccountStatus {
	t.Helper()
	list, err := e.st.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, s := range list {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("account %d not listed", id)
	return accounts.AccountStatus{}
}

func countAccounts(t *testing.T, d *db.DB) int {
	t.Helper()
	var n int
	if err := d.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM accounts`).Scan(&n); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	return n
}

func nextMidnight(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
}

func TestRejectsNonPremiumUser(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		e := newEnv(d)
		_, err := e.st.Add(context.Background(),
			accounts.Account{Kind: "user", Label: "plain", Enabled: true}, []byte("s"))
		if !errors.Is(err, accounts.ErrNotPremium) {
			t.Fatalf("add non-premium user: err %v, want ErrNotPremium", err)
		}
		if n := countAccounts(t, d); n != 0 {
			t.Fatalf("rows after rejected add: %d, want 0", n)
		}
		e.premium(t, "prem")
		e.bot(t, "bot")
		if n := countAccounts(t, d); n != 2 {
			t.Fatalf("rows after valid adds: %d, want 2", n)
		}
	})
}

func TestListShowsQuotaAndUsage(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		e := newEnv(d)
		bot := e.bot(t, "bot")
		prem := e.premium(t, "prem")
		custom := e.add(t, accounts.Account{Kind: "bot", Label: "custom", Enabled: true, DailyQuota: 5 * gb})
		e.record(t, bot, 3*gb)
		e.record(t, bot, 2*gb)
		e.record(t, custom, 7*gb) // over quota: remaining floors at zero

		s := e.status(t, bot)
		if s.Kind != "bot" || s.Label != "bot" || !s.Enabled || s.Premium {
			t.Fatalf("bot status %+v", s)
		}
		if s.DailyQuota != accounts.DefaultBotDailyQuota || accounts.DefaultBotDailyQuota != 150*gb {
			t.Fatalf("bot quota %d, want default %d (150 GB)", s.DailyQuota, accounts.DefaultBotDailyQuota)
		}
		if s.UsedToday != 5*gb || s.RemainingToday != 145*gb {
			t.Fatalf("bot used %d remaining %d, want 5 GB / 145 GB", s.UsedToday, s.RemainingToday)
		}
		p := e.status(t, prem)
		if p.DailyQuota != accounts.DefaultPremiumDailyQuota || accounts.DefaultPremiumDailyQuota != 100*gb {
			t.Fatalf("premium quota %d, want default %d (100 GB)", p.DailyQuota, accounts.DefaultPremiumDailyQuota)
		}
		if !p.Premium || p.Kind != "user" || p.UsedToday != 0 || p.RemainingToday != 100*gb {
			t.Fatalf("premium status %+v", p)
		}
		c := e.status(t, custom)
		if c.DailyQuota != 5*gb || c.UsedToday != 7*gb || c.RemainingToday != 0 {
			t.Fatalf("custom status quota %d used %d remaining %d, want 5 GB / 7 GB / 0",
				c.DailyQuota, c.UsedToday, c.RemainingToday)
		}

		var requests int64
		if err := d.QueryRowContext(context.Background(), d.Rebind(
			`SELECT requests FROM account_usage WHERE account_id = ? AND day = ?`),
			bot, "2026-12-02").Scan(&requests); err != nil {
			t.Fatalf("read usage row: %v", err)
		}
		if requests != 2 {
			t.Fatalf("requests %d, want 2", requests)
		}
	})
}

func TestClassRouting(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		e := newEnv(d)
		prem := e.premium(t, "prem")
		bot1 := e.bot(t, "bot1")
		bot2 := e.bot(t, "bot2")
		e.record(t, bot1, 10*gb) // bot2 has the most remaining quota
		// A disabled bot with the most quota of all is never picked.
		off := e.add(t, accounts.Account{Kind: "bot", Label: "off", DailyQuota: 1000 * gb})
		e.setEnabled(t, off, false)
		// A non-Premium user session that bypassed Add is never used.
		if _, err := d.ExecContext(context.Background(), d.Rebind(
			`INSERT INTO accounts (kind, label, is_premium, enabled, daily_quota_bytes, created_at)
			 VALUES ('user', 'plain', FALSE, TRUE, ?, ?)`), 1000*gb, t0); err != nil {
			t.Fatalf("insert plain user: %v", err)
		}

		for range 3 {
			if id := e.pick(t, plan.ClassBot, gb); id != bot2 {
				t.Fatalf("ClassBot picked %d, want bot2 %d (most remaining)", id, bot2)
			}
			if id := e.pick(t, plan.ClassPremium, gb); id != prem {
				t.Fatalf("ClassPremium picked %d, want premium %d", id, prem)
			}
			if id := e.pick(t, plan.ClassAny, gb); id != prem {
				t.Fatalf("ClassAny picked %d, want premium %d while it has quota", id, prem)
			}
		}

		// Premium nearly exhausted: ClassAny falls back to the best bot,
		// ClassPremium has nothing and ClassBot is unaffected.
		e.record(t, prem, 99*gb+gb/2)
		if id := e.pick(t, plan.ClassAny, gb); id != bot2 {
			t.Fatalf("ClassAny after premium quota ran low picked %d, want bot2 %d", id, bot2)
		}
		na := e.noAccount(t, plan.ClassPremium, gb)
		if want := nextMidnight(t0); !na.RetryAt.Equal(want) {
			t.Fatalf("ClassPremium RetryAt %v, want next midnight %v", na.RetryAt, want)
		}
		if id := e.pick(t, plan.ClassBot, gb); id == prem {
			t.Fatalf("ClassBot returned the premium account while bots are eligible")
		}
		// Small parts still fit the premium account and still prefer it.
		if id := e.pick(t, plan.ClassAny, gb/4); id != prem {
			t.Fatalf("ClassAny small part picked %d, want premium %d", id, prem)
		}
	})
}

func TestQuotaExhaustionShiftsLoad(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		e := newEnv(d)
		bot1 := e.bot(t, "bot1")
		bot2 := e.bot(t, "bot2")
		e.record(t, bot1, 149*gb)
		if id := e.pick(t, plan.ClassBot, 2*gb); id != bot2 {
			t.Fatalf("2 GB picked %d, want bot2 %d", id, bot2)
		}

		// bot2 now has less remaining than bot1 but bot1 cannot fit 2 GB:
		// quota is a filter, not just a preference.
		e.record(t, bot2, 149*gb-gb/2) // bot2 remaining 1.5 GB, bot1 1 GB
		if id := e.pick(t, plan.ClassBot, gb+gb/4); id != bot2 {
			t.Fatalf("1.25 GB picked %d, want bot2 %d", id, bot2)
		}
		e.record(t, bot2, gb) // bot2 remaining 0.5 GB, bot1 1 GB
		if id := e.pick(t, plan.ClassBot, gb); id != bot1 {
			t.Fatalf("1 GB picked %d, want bot1 %d (exactly its remaining quota)", id, bot1)
		}
		e.noAccount(t, plan.ClassBot, 2*gb)
	})
}

func TestFloodWaitPausesOnlyThatAccount(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		e := newEnv(d)
		bot1 := e.bot(t, "bot1")
		bot2 := e.bot(t, "bot2")
		e.record(t, bot1, 10*gb) // unpaused, bot2 is preferred
		if id := e.pick(t, plan.ClassBot, gb); id != bot2 {
			t.Fatalf("before flood picked %d, want bot2 %d", id, bot2)
		}

		if err := e.r.Report(ctx, bot2, fmt.Errorf("upload piece: %w", tg.FloodWait{Seconds: 38})); err != nil {
			t.Fatalf("report flood wait: %v", err)
		}
		for range 3 {
			if id := e.pick(t, plan.ClassBot, gb); id != bot1 {
				t.Fatalf("during pause picked %d, want bot1 %d", id, bot1)
			}
		}
		s2 := e.status(t, bot2)
		if want := micro(t0).Add(38 * time.Second); !s2.PausedUntil.Equal(want) {
			t.Fatalf("bot2 paused until %v, want %v", s2.PausedUntil, want)
		}
		if s2.LastError != "upload piece: tg: FLOOD_WAIT_38" {
			t.Fatalf("bot2 last error %q", s2.LastError)
		}
		if s1 := e.status(t, bot1); !s1.PausedUntil.IsZero() || s1.LastError != "" {
			t.Fatalf("bot1 touched by bot2's flood: %+v", s1)
		}

		// A shorter flood wait does not cut an existing pause short.
		if err := e.r.Report(ctx, bot2, tg.FloodWait{Seconds: 5}); err != nil {
			t.Fatalf("report short flood wait: %v", err)
		}
		e.clk.Advance(37 * time.Second)
		if id := e.pick(t, plan.ClassBot, gb); id != bot1 {
			t.Fatalf("at +37s picked %d, want bot1 %d", id, bot1)
		}

		e.clk.Advance(2 * time.Second) // +39s
		if id := e.pick(t, plan.ClassBot, gb); id != bot2 {
			t.Fatalf("after pause picked %d, want bot2 %d", id, bot2)
		}

		// Other errors are recorded but do not pause; nil clears them.
		if err := e.r.Report(ctx, bot2, errors.New("connection reset")); err != nil {
			t.Fatalf("report error: %v", err)
		}
		if s := e.status(t, bot2); s.LastError != "connection reset" {
			t.Fatalf("last error %q, want %q", s.LastError, "connection reset")
		}
		if id := e.pick(t, plan.ClassBot, gb); id != bot2 {
			t.Fatalf("after plain error picked %d, want bot2 %d (no pause)", id, bot2)
		}
		if err := e.r.Report(ctx, bot2, nil); err != nil {
			t.Fatalf("report nil: %v", err)
		}
		if s := e.status(t, bot2); s.LastError != "" {
			t.Fatalf("last error after nil report %q, want empty", s.LastError)
		}
	})
}

func TestNoAccountGivesRetryAt(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		e := newEnv(d)

		// No account of the class at all: zero RetryAt.
		if na := e.noAccount(t, plan.ClassBot, gb); !na.RetryAt.IsZero() {
			t.Fatalf("empty pool RetryAt %v, want zero", na.RetryAt)
		}
		bot1 := e.bot(t, "bot1")
		bot2 := e.bot(t, "bot2")
		if na := e.noAccount(t, plan.ClassPremium, gb); !na.RetryAt.IsZero() {
			t.Fatalf("ClassPremium with only bots RetryAt %v, want zero", na.RetryAt)
		}
		// A part above every daily quota never fits: waiting cannot help.
		if na := e.noAccount(t, plan.ClassBot, accounts.DefaultBotDailyQuota+1); !na.RetryAt.IsZero() {
			t.Fatalf("part above every quota RetryAt %v, want zero", na.RetryAt)
		}

		// All paused: the earliest pause end.
		if err := e.r.Report(ctx, bot1, tg.FloodWait{Seconds: 60}); err != nil {
			t.Fatal(err)
		}
		if err := e.r.Report(ctx, bot2, tg.FloodWait{Seconds: 30}); err != nil {
			t.Fatal(err)
		}
		na := e.noAccount(t, plan.ClassBot, gb)
		if want := micro(t0).Add(30 * time.Second); !na.RetryAt.Equal(want) {
			t.Fatalf("RetryAt %v, want earliest pause end %v", na.RetryAt, want)
		}
		if na.Error() == "" {
			t.Fatal("ErrNoAccount has an empty message")
		}

		// bot2's quota is also exhausted: it is blocked until midnight, so
		// bot1's later pause end is the earliest retry.
		e.record(t, bot2, accounts.DefaultBotDailyQuota)
		na = e.noAccount(t, plan.ClassBot, gb)
		if want := micro(t0).Add(60 * time.Second); !na.RetryAt.Equal(want) {
			t.Fatalf("RetryAt %v, want bot1 pause end %v", na.RetryAt, want)
		}

		// Pauses over, bot1 also out of quota: next UTC midnight.
		e.record(t, bot1, accounts.DefaultBotDailyQuota-gb/2)
		e.clk.Advance(2 * time.Minute)
		na = e.noAccount(t, plan.ClassBot, gb)
		if want := nextMidnight(t0); !na.RetryAt.Equal(want) {
			t.Fatalf("RetryAt %v, want next midnight %v", na.RetryAt, want)
		}
		// A pause that ends after midnight wins over the quota reset.
		if err := e.r.Report(ctx, bot1, tg.FloodWait{Seconds: 24 * 3600}); err != nil {
			t.Fatal(err)
		}
		na = e.noAccount(t, plan.ClassBot, gb)
		if want := nextMidnight(t0); !na.RetryAt.Equal(want) {
			t.Fatalf("RetryAt %v, want bot2's midnight %v", na.RetryAt, want)
		}
		if err := e.r.Report(ctx, bot2, tg.FloodWait{Seconds: 24 * 3600}); err != nil {
			t.Fatal(err)
		}
		na = e.noAccount(t, plan.ClassBot, gb)
		if want := micro(t0).Add(2*time.Minute + 24*time.Hour); !na.RetryAt.Equal(want) {
			t.Fatalf("RetryAt %v, want pause end %v", na.RetryAt, want)
		}
	})
}

func TestQuotaResetsAtUTCMidnight(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		e := newEnv(d)
		// 01:30 at UTC+3 is still 2026-12-02 in UTC.
		e.clk.Set(time.Date(2026, 12, 3, 1, 30, 0, 0, time.FixedZone("UTC+3", 3*3600)))
		bot := e.bot(t, "bot")
		e.record(t, bot, accounts.DefaultBotDailyQuota-gb/2)
		if s := e.status(t, bot); s.UsedToday != accounts.DefaultBotDailyQuota-gb/2 {
			t.Fatalf("used today %d, want %d", s.UsedToday, accounts.DefaultBotDailyQuota-gb/2)
		}
		midnight := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
		if na := e.noAccount(t, plan.ClassBot, gb); !na.RetryAt.Equal(midnight) {
			t.Fatalf("RetryAt %v, want %v", na.RetryAt, midnight)
		}

		e.clk.Set(midnight.Add(-time.Nanosecond))
		e.noAccount(t, plan.ClassBot, gb)

		e.clk.Set(midnight)
		if id := e.pick(t, plan.ClassBot, gb); id != bot {
			t.Fatalf("after midnight picked %d, want %d", id, bot)
		}
		s := e.status(t, bot)
		if s.UsedToday != 0 || s.RemainingToday != accounts.DefaultBotDailyQuota {
			t.Fatalf("after midnight used %d remaining %d, want 0 / full", s.UsedToday, s.RemainingToday)
		}
	})
}

func TestConcurrentPicksReserveQuota(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		e := newEnv(d)
		bot := e.add(t, accounts.Account{Kind: "bot", Label: "small", Enabled: true, DailyQuota: 10 * gb})

		const streams = 8
		var (
			wg      sync.WaitGroup
			start   = make(chan struct{})
			mu      sync.Mutex
			won     int
			refused int
			winner  accounts.Reservation
		)
		for range streams {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res, err := e.r.Pick(ctx, plan.ClassBot, 6*gb)
				var na accounts.ErrNoAccount
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil && res.Account.ID == bot:
					won++
					winner = res
				case errors.As(err, &na):
					refused++
				default:
					t.Errorf("pick: account %d, err %v", res.Account.ID, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if won != 1 || refused != streams-1 {
			t.Fatalf("won %d refused %d, want 1 and %d: 10 GB fits one 6 GB part", won, refused, streams-1)
		}

		// A 4 GB part still fits next to the 6 GB reservation; nothing more.
		small, err := e.r.Pick(ctx, plan.ClassBot, 4*gb)
		if err != nil {
			t.Fatalf("4 GB pick next to reservation: %v", err)
		}
		// Blocked only by in-flight reservations, not by usage: those settle
		// within one part upload, so retry soon rather than at midnight.
		if na := e.noAccount(t, plan.ClassBot, 1); !na.RetryAt.Equal(micro(t0).Add(30 * time.Second)) {
			t.Fatalf("reservation-blocked RetryAt %v, want now+30s", na.RetryAt)
		}

		// Release returns reserved quota; CommitWith turns it into usage. Both
		// are idempotent, so a retried or deferred call cannot double-count
		// or free someone else's reservation.
		small.Release()
		small.Release()
		if err := commit(ctx, small); err != nil {
			t.Fatalf("commit after release: %v", err)
		}
		for range 2 {
			if err := commit(ctx, winner); err != nil {
				t.Fatalf("commit: %v", err)
			}
		}
		winner.Release()
		if s := e.status(t, bot); s.UsedToday != 6*gb || s.RemainingToday != 4*gb {
			t.Fatalf("after commit used %d remaining %d, want 6 GB / 4 GB", s.UsedToday, s.RemainingToday)
		}
		if id := e.pick(t, plan.ClassBot, 4*gb); id != bot {
			t.Fatalf("4 GB after commit picked %d", id)
		}
		e.noAccount(t, plan.ClassBot, 4*gb+1)
	})
}

func TestConcurrentCommits(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		e := newEnv(d)
		bot := e.bot(t, "bot")
		const n = 20
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := e.r.Pick(ctx, plan.ClassBot, int64(i+1))
				if err == nil {
					err = commit(ctx, res)
				}
				if err != nil {
					t.Errorf("commit: %v", err)
				}
			}()
		}
		wg.Wait()
		var bytes, requests int64
		if err := d.QueryRowContext(ctx, d.Rebind(
			`SELECT bytes_uploaded, requests FROM account_usage WHERE account_id = ?`), bot).
			Scan(&bytes, &requests); err != nil {
			t.Fatalf("read usage: %v", err)
		}
		if bytes != n*(n+1)/2 || requests != n {
			t.Fatalf("bytes %d requests %d, want %d and %d", bytes, requests, n*(n+1)/2, n)
		}
	})
}

// TestClassBotFallsBackToPremium: ClassBot parts prefer bots but a Premium
// session may carry them when no bot can (ruling R10); non-Premium user
// sessions never do.
func TestClassBotFallsBackToPremium(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		e := newEnv(d)
		// A non-Premium user session that bypassed Add is never used.
		if _, err := d.ExecContext(ctx, d.Rebind(
			`INSERT INTO accounts (kind, label, is_premium, enabled, daily_quota_bytes, created_at)
			 VALUES ('user', 'plain', FALSE, TRUE, ?, ?)`), 1000*gb, t0); err != nil {
			t.Fatalf("insert plain user: %v", err)
		}
		if na := e.noAccount(t, plan.ClassBot, gb); !na.RetryAt.IsZero() {
			t.Fatalf("only a non-Premium user: RetryAt %v, want zero", na.RetryAt)
		}

		prem := e.premium(t, "prem")
		if id := e.pick(t, plan.ClassBot, gb); id != prem {
			t.Fatalf("only a Premium session: ClassBot picked %d, want %d", id, prem)
		}

		bot1 := e.bot(t, "bot1")
		bot2 := e.bot(t, "bot2")
		if id := e.pick(t, plan.ClassBot, gb); id != bot1 && id != bot2 {
			t.Fatalf("bots available: ClassBot picked %d, want a bot", id)
		}

		// Every bot FLOOD_WAIT-paused: the Premium session takes the part.
		for _, b := range []int64{bot1, bot2} {
			if err := e.r.Report(ctx, b, tg.FloodWait{Seconds: 60}); err != nil {
				t.Fatal(err)
			}
		}
		if id := e.pick(t, plan.ClassBot, gb); id != prem {
			t.Fatalf("all bots paused: ClassBot picked %d, want premium %d", id, prem)
		}
		// Pauses over, bots preferred again; then disabled bots fall back too.
		e.clk.Advance(61 * time.Second)
		if id := e.pick(t, plan.ClassBot, gb); id == prem {
			t.Fatal("bots unpaused: ClassBot still picked the premium session")
		}
		for _, b := range []int64{bot1, bot2} {
			e.setEnabled(t, b, false)
		}
		if id := e.pick(t, plan.ClassBot, gb); id != prem {
			t.Fatalf("all bots disabled: ClassBot picked %d, want premium %d", id, prem)
		}
		// ClassPremium stays strict: re-enabled bots never serve it.
		for _, b := range []int64{bot1, bot2} {
			e.setEnabled(t, b, true)
		}
		e.record(t, prem, accounts.DefaultPremiumDailyQuota)
		if na := e.noAccount(t, plan.ClassPremium, gb); !na.RetryAt.Equal(nextMidnight(t0)) {
			t.Fatalf("ClassPremium with exhausted premium RetryAt %v, want midnight", na.RetryAt)
		}
	})
}

// TestAddIgnoresEnabledAndDisabledIsSkipped: an account is usable as soon
// as it is added (a zero Enabled field must not create a dead account), and
// a disabled one stays out of rotation until it is enabled again.
func TestAddIgnoresEnabledAndDisabledIsSkipped(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		e := newEnv(d)
		bot := e.add(t, accounts.Account{Kind: "bot", Label: "b"}) // Enabled left false
		if s := e.status(t, bot); !s.Enabled {
			t.Fatal("added account is disabled")
		}
		if id := e.pick(t, plan.ClassBot, gb); id != bot {
			t.Fatalf("picked %d, want %d", id, bot)
		}
		e.setEnabled(t, bot, false)
		if s := e.status(t, bot); s.Enabled {
			t.Fatal("the account is still enabled")
		}
		if na := e.noAccount(t, plan.ClassBot, gb); !na.RetryAt.IsZero() {
			t.Fatalf("only a disabled bot: RetryAt %v, want zero", na.RetryAt)
		}
		e.setEnabled(t, bot, true)
		if id := e.pick(t, plan.ClassBot, gb); id != bot {
			t.Fatalf("re-enabled: picked %d, want %d", id, bot)
		}
	})
}

// TestReservationCommitFailureKeepsReservation: if recording usage fails,
// the bytes stay reserved (the upload did happen), and a later Commit
// records them exactly once.
func TestReservationCommitFailureKeepsReservation(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		e := newEnv(d)
		bot := e.add(t, accounts.Account{Kind: "bot", Label: "b", DailyQuota: 10 * gb})
		res, err := e.r.Pick(ctx, plan.ClassBot, 6*gb)
		if err != nil {
			t.Fatal(err)
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := commit(cancelled, res); err == nil {
			t.Fatal("commit with a cancelled context succeeded")
		}
		e.noAccount(t, plan.ClassBot, 5*gb) // still reserved
		if err := commit(ctx, res); err != nil {
			t.Fatalf("retried commit: %v", err)
		}
		res.Release() // settled: no-op
		if s := e.status(t, bot); s.UsedToday != 6*gb {
			t.Fatalf("used %d, want 6 GB recorded once", s.UsedToday)
		}
		e.noAccount(t, plan.ClassBot, 5*gb) // usage now, not reservation
		if id := e.pick(t, plan.ClassBot, 4*gb); id != bot {
			t.Fatalf("picked %d", id)
		}
	})
}

func TestQuotaCommitAcrossRouters(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		e := newEnv(database)
		e.add(t, accounts.Account{Kind: accounts.KindBot, DailyQuota: 10})
		ctx := t.Context()
		other := accounts.NewRouter(accounts.NewStore(database, e.clk.Now), e.clk.Now)
		first, err := e.r.Pick(ctx, plan.ClassBot, 6)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Release()
		second, err := other.Pick(ctx, plan.ClassBot, 6)
		if err != nil {
			t.Fatal(err)
		}
		defer second.Release()

		committed := make(chan error, 2)
		for _, reservation := range []accounts.Reservation{first, second} {
			go func() {
				committed <- reservation.CommitWith(ctx, func(*sql.Tx) error { return nil })
			}()
		}
		var successes, deferred int
		for range 2 {
			err := <-committed
			var unavailable accounts.ErrNoAccount
			switch {
			case err == nil:
				successes++
			case errors.As(err, &unavailable) && unavailable.RetryAt.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)):
				deferred++
			default:
				t.Fatalf("unexpected quota commit error: %v", err)
			}
		}
		list, err := e.st.List(ctx)
		if err != nil || len(list) != 1 || list[0].UsedToday != 6 || successes != 1 || deferred != 1 {
			t.Fatalf("expected one committed charge and one quota retry: %+v, %v, %d/%d", list, err, successes, deferred)
		}
	})
}

// TestPickEligiblePrefersIdleAccounts: parts sent at the same time go to
// different accounts of the preferred kind, whatever their quotas.
func TestPickEligiblePrefersIdleAccounts(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		e := newEnv(d)
		full, used, prem := e.bot(t, "full quota"), e.bot(t, "used"), e.premium(t, "premium")
		e.record(t, used, 50*gb)
		for _, tc := range []struct {
			name   string
			active map[int64]int
			want   int64
		}{
			{"equal load goes by quota", map[int64]int{full: 1, used: 1, prem: 0}, full},
			{"idle before quota", map[int64]int{full: 1, used: 0, prem: 0}, used},
			{"kind before load", map[int64]int{full: 2, prem: 0}, full},
			{"only listed accounts", map[int64]int{prem: 3}, prem},
		} {
			res, err := e.r.PickEligible(ctx, plan.ClassBot, gb, tc.active)
			if err != nil || res.Account.ID != tc.want {
				t.Errorf("%s: account %d, %v, want %d", tc.name, res.Account.ID, err, tc.want)
			}
			res.Release()
		}
		if _, err := e.r.PickEligible(ctx, plan.ClassBot, gb, map[int64]int{}); !errors.As(err, new(accounts.ErrNoAccount)) {
			t.Errorf("no candidates: %v", err)
		}
	})
}

// TestSequentialPartsRotate: Telegram limits how many messages a bot posts per
// minute, so small files uploaded one after another go to all bots in turn even
// if one of them has the most quota left.
func TestSequentialPartsRotate(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		e := newEnv(d)
		a, b, c, prem := e.bot(t, "a"), e.bot(t, "b"), e.bot(t, "c"), e.premium(t, "premium")
		e.record(t, a, 100*gb)
		e.record(t, b, 50*gb)
		upload := func(active map[int64]int, want int64) {
			t.Helper()
			res, err := e.r.PickEligible(ctx, plan.ClassBot, 1000, active)
			if err != nil || res.Account.ID != want {
				t.Fatalf("picked %d, %v, want %d", res.Account.ID, err, want)
			}
			if err := commit(ctx, res); err != nil {
				t.Fatal(err)
			}
			e.clk.Advance(time.Second)
		}
		// Unequal quotas decide only between bots that sent equally many parts.
		for range 3 {
			for _, want := range []int64{c, b, a} {
				upload(nil, want)
			}
		}
		// A part that is not routed leaves no trace, and load and kind still
		// come first.
		for range 3 {
			if id := e.pick(t, plan.ClassBot, 1000); id != c {
				t.Fatalf("picked %d, want %d", id, c)
			}
		}
		upload(map[int64]int{a: 1, b: 1, c: 0, prem: 0}, c)
		upload(map[int64]int{a: 1, b: 1, c: 0, prem: 0}, c)
		upload(nil, b)
		// A minute later the quota decides again.
		e.clk.Advance(time.Minute)
		upload(nil, c)
	})
}
