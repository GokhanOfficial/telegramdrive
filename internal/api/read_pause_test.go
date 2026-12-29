package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// readFaults fails the reads of single accounts and records who was asked.
type readFaults struct {
	tg.Storage
	mu   sync.Mutex
	fail map[tg.AccountID]error
	used []tg.AccountID
}

func (s *readFaults) ReadRange(ctx context.Context, id tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	s.mu.Lock()
	s.used = append(s.used, id)
	err := s.fail[id]
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Storage.ReadRange(ctx, id, ref, offset, limit)
}

// readers returns the accounts asked since the last call.
func (s *readFaults) readers() []tg.AccountID {
	s.mu.Lock()
	defer s.mu.Unlock()
	used := s.used
	s.used = nil
	return used
}

// addBot gives channel 1 another bot.
func addBot(t *testing.T, s *server) (id int64) {
	t.Helper()
	if err := s.db.QueryRowContext(t.Context(), s.db.Rebind("INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?) RETURNING id"),
		time.Now().UTC()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (?,1,TRUE)", id)
	return id
}

func pausedUntil(t *testing.T, s *server, account int64) time.Time {
	t.Helper()
	var until nullableTime
	if err := s.db.QueryRowContext(t.Context(), s.db.Rebind("SELECT paused_until FROM accounts WHERE id = ?"), account).Scan(&until); err != nil {
		t.Fatal(err)
	}
	if until.value == nil {
		return time.Time{}
	}
	return *until.value
}

// endsIn reports whether at is about d away, allowing for a slow test run.
func endsIn(at time.Time, d time.Duration) bool {
	left := time.Until(at)
	return left <= d+time.Second && left > d-30*time.Second
}

func readNode(t *testing.T, s *server, id int64) ([]byte, error) {
	t.Helper()
	_, r, err := s.openDownload(t.Context(), 1, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// Telegram limits posts far more tightly than reads: an account paused by a
// post still serves downloads, but only if no other account can.
func TestPausedAccountIsTheLastReader(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		reads := &readFaults{Storage: storage, fail: make(map[tg.AccountID]error)}
		s.storage = reads
		content := []byte("still readable")
		id := uploadInto(t, s, 0, "stored.txt", content, func() {})

		u := correctnessUpload(t, s, "next", 1)
		p := correctnessPart(t, s, u)
		storage.FailNext("SendDocument", tg.FloodWait{Seconds: 600})
		if err := s.storeChunk(ctx, u, &p, 1, "owner", 0, 1, bytes.NewReader([]byte{1}), func() {}); !errors.As(err, new(tg.FloodWait)) {
			t.Fatalf("post = %v, want a FloodWait", err)
		}
		if !endsIn(pausedUntil(t, s, 1), 600*time.Second) {
			t.Fatal("the post did not pause its account")
		}
		check := func(want ...tg.AccountID) {
			t.Helper()
			if data, err := readNode(t, s, id); err != nil || !bytes.Equal(data, content) {
				t.Fatalf("read %q, %v", data, err)
			}
			if used := reads.readers(); !slices.Equal(used, want) {
				t.Fatalf("readers = %v, want %v", used, want)
			}
		}
		check(1)
		addBot(t, s)
		check(2)
		reads.fail[2] = errors.New("offline")
		check(2, 1)
		if ids, err := s.channelAccounts(ctx, 1, nil, false); err != nil || !slices.Equal(ids, []tg.AccountID{2}) {
			t.Fatalf("accounts for writes = %v, %v; the paused one must not be among them", ids, err)
		}
	})
}

func TestReadFloodIsReportedAndRemembered(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		addBot(t, s)
		reads := &readFaults{Storage: storage, fail: make(map[tg.AccountID]error)}
		s.storage = reads
		content := pipelinePayload(tg.MaxReadLimit+1, 9) // two windows
		id := uploadInto(t, s, 0, "stored.bin", content, func() {})
		read := func(want ...tg.AccountID) error {
			t.Helper()
			data, err := readNode(t, s, id)
			if err == nil && !bytes.Equal(data, content) {
				t.Fatal("content differs")
			}
			if used := reads.readers(); !slices.Equal(used, want) {
				t.Fatalf("readers = %v, want %v (%v)", used, want, err)
			}
			return err
		}

		reads.fail[1] = tg.FloodWait{Seconds: 600}
		if err := read(1, 2, 2); err != nil {
			t.Fatal(err)
		}
		if !endsIn(pausedUntil(t, s, 1), 600*time.Second) {
			t.Fatal("the read did not pause its account")
		}
		if err := read(2, 2); err != nil { // another download knows as well
			t.Fatal(err)
		}
		reads.fail[2] = tg.FloodWait{Seconds: 60}
		if err := read(2); !errors.As(err, new(tg.FloodWait)) {
			t.Fatalf("download = %v, want the FloodWait", err)
		}

		// Now nobody can read. The response has to say so and until when, and
		// must not cost another call. The shorter pause counts.
		var unavailable accounts.ErrNoAccount
		if err := read(); !errors.As(err, &unavailable) || !endsIn(unavailable.RetryAt, time.Minute) {
			t.Fatalf("download = %v, want ErrNoAccount for a minute", err)
		}
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		names := []string{"stored.bin"}
		for name, tc := range map[string]struct {
			serve  func(http.ResponseWriter, *http.Request)
			status int
			body   string
			retry  bool
		}{
			"API": {func(w http.ResponseWriter, r *http.Request) {
				r.SetPathValue("id", strconv.FormatInt(id, 10))
				s.content(w, r, user{ID: "1"}, "")
			}, http.StatusServiceUnavailable, "account_unavailable", true},
			"S3": {func(w http.ResponseWriter, r *http.Request) {
				if err := d.s3Content(w, r, s3Path{names: names}); err != nil {
					s3Error(w, r, err)
				}
			}, http.StatusServiceUnavailable, "<Code>SlowDown</Code>", false},
			"WebDAV": {func(w http.ResponseWriter, r *http.Request) {
				d.davContent(w, r, names)
			}, http.StatusTooManyRequests, "", true},
		} {
			w := httptest.NewRecorder()
			tc.serve(w, httptest.NewRequest("GET", "/", nil))
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) {
				t.Errorf("%s: %d %s", name, w.Code, w.Body)
			}
			if after, err := strconv.Atoi(w.Header().Get("Retry-After")); tc.retry && (err != nil || after < 30 || after > 61) {
				t.Errorf("%s: Retry-After = %q", name, w.Header().Get("Retry-After"))
			}
		}
		if used := reads.readers(); len(used) != 0 {
			t.Errorf("flooded accounts %v were asked again", used)
		}
	})
}

func TestReadFailuresByKind(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		addBot(t, s)
		reads := &readFaults{Storage: storage, fail: make(map[tg.AccountID]error)}
		s.storage = reads
		id := uploadInto(t, s, 0, "stored.txt", []byte("content"), func() {})

		// Message IDs are channel-wide, so no other account finds it either.
		reads.fail[1] = tg.ErrNotFound
		if _, err := readNode(t, s, id); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("missing message = %v", err)
		}
		if used := reads.readers(); !slices.Equal(used, []tg.AccountID{1}) || !pausedUntil(t, s, 1).IsZero() {
			t.Fatalf("missing message: asked %v, pause %v", used, pausedUntil(t, s, 1))
		}

		reads.fail[1] = tg.ErrAuthRevoked
		for _, want := range [][]tg.AccountID{{1, 2}, {2}} {
			if data, err := readNode(t, s, id); err != nil || string(data) != "content" {
				t.Fatalf("read %q, %v", data, err)
			}
			if used := reads.readers(); !slices.Equal(used, want) {
				t.Fatalf("revoked account: asked %v, want %v", used, want)
			}
		}

		// A drive without any account is broken, not busy.
		correctnessSQL(t, s, "UPDATE accounts SET enabled = FALSE")
		if _, err := readNode(t, s, id); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("no enabled account = %v", err)
		}
	})
}

// A write pause of every bot must not send bulk downloads through a person's
// own Telegram session.
func TestPausedBotsReadBeforePremiumSessions(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		reads := &readFaults{Storage: storage, fail: make(map[tg.AccountID]error)}
		s.storage = reads
		id := uploadInto(t, s, 0, "stored.txt", []byte("content"), func() {})
		premium := func() int64 {
			account := addBot(t, s)
			correctnessSQL(t, s, "UPDATE accounts SET kind = 'user', is_premium = TRUE WHERE id = ?", account)
			return account
		}
		pauseAccount := func(account int64) {
			correctnessSQL(t, s, "UPDATE accounts SET paused_until = ? WHERE id = ?", time.Now().UTC().Add(time.Hour), account)
		}
		check := func(bots int, want ...tg.AccountID) {
			t.Helper()
			if got, n, err := s.channelReaders(ctx, 1, nil); err != nil || n != bots || !slices.Equal(got, want) {
				t.Fatalf("readers = %v with %d bots, %v; want %v with %d", got, n, err, want, bots)
			}
		}
		premium() // 2
		pauseAccount(1)
		check(1, 1, 2)
		if data, err := readNode(t, s, id); err != nil || string(data) != "content" {
			t.Fatalf("read %q, %v", data, err)
		}
		if used := reads.readers(); !slices.Equal(used, []tg.AccountID{1}) {
			t.Fatalf("read through %v, want the paused bot", used)
		}
		addBot(t, s) // 3
		premium()    // 4
		pauseAccount(2)
		check(1, 3, 1, 4, 2)
		pauseAccount(3)
		check(2, 1, 3, 4, 2)
		if ids, err := s.channelAccounts(ctx, 1, nil, false); err != nil || !slices.Equal(ids, []tg.AccountID{4}) {
			t.Fatalf("accounts for writes = %v, %v", ids, err)
		}
	})
}
