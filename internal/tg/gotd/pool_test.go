package gotd

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// selfInvoker answers every call with a user (users.getUsers result) or
// with the next error of errs.
func selfInvoker(errs ...error) tdtg.Invoker {
	var mu sync.Mutex
	return telegram.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		mu.Lock()
		if len(errs) > 0 {
			err := errs[0]
			errs = errs[1:]
			mu.Unlock()
			return err
		}
		mu.Unlock()
		var b bin.Buffer
		res := &tdtg.UserClassVector{Elems: []tdtg.UserClass{&tdtg.User{ID: 1}}}
		if err := res.Encode(&b); err != nil {
			return err
		}
		return out.Decode(&b)
	})
}

// poolStorage returns a Storage whose clients are "connected" by connect
// instead of dialing Telegram.
func poolStorage(t *testing.T, cfg Config, connect func(ctx context.Context, a *account) error) *Storage {
	t.Helper()
	s := New(cfg, nil, nil)
	s.connect = connect
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// waitFor polls cond for up to 5s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *Storage) hasAccount(id tg.AccountID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accounts[id] != nil
}

func TestPoolConcurrentFirstUseStartsOneClient(t *testing.T) {
	var starts atomic.Int32
	gate := make(chan struct{})
	s := poolStorage(t, Config{}, func(ctx context.Context, a *account) error {
		starts.Add(1)
		<-gate
		a.api = tdtg.NewClient(selfInvoker())
		return nil
	})
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() { _, errs[i] = s.Self(context.Background(), testAcct) })
	}
	waitFor(t, "all callers waiting", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		a := s.accounts[testAcct]
		return a != nil && a.inflight == n
	})
	close(gate)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("started %d clients, want 1", got)
	}
}

func TestPoolStopsIdleClients(t *testing.T) {
	var starts atomic.Int32
	s := poolStorage(t, Config{IdleTimeout: 50 * time.Millisecond}, func(ctx context.Context, a *account) error {
		starts.Add(1)
		a.api = tdtg.NewClient(selfInvoker())
		return nil
	})
	ctx := context.Background()
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "idle client stopped", func() bool { return !s.hasAccount(testAcct) })
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatal(err)
	}
	if got := starts.Load(); got != 2 {
		t.Fatalf("started %d clients, want 2 (restart after idle stop)", got)
	}
}

func TestPoolRevokedUntilForget(t *testing.T) {
	var starts atomic.Int32
	s := poolStorage(t, Config{}, func(ctx context.Context, a *account) error {
		if starts.Add(1) == 1 {
			a.api = tdtg.NewClient(selfInvoker(tgerr.New(401, "AUTH_KEY_UNREGISTERED")))
		} else {
			a.api = tdtg.NewClient(selfInvoker())
		}
		return nil
	})
	ctx := context.Background()
	if _, err := s.Self(ctx, testAcct); !errors.Is(err, tg.ErrAuthRevoked) {
		t.Fatalf("Self: %v, want ErrAuthRevoked", err)
	}
	s.peers.set(testAcct, 777, 1)
	if _, err := s.Self(ctx, testAcct); !errors.Is(err, tg.ErrAuthRevoked) {
		t.Fatalf("Self after revocation: %v, want ErrAuthRevoked", err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("started %d clients, want 1 (a revoked account is not restarted)", got)
	}
	s.Forget(testAcct)
	if _, ok := s.peers.get(testAcct, 777); ok {
		t.Fatal("Forget kept cached peers")
	}
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatalf("Self after Forget: %v", err)
	}
	if got := starts.Load(); got != 2 {
		t.Fatalf("started %d clients, want 2", got)
	}
}

func TestPoolRevokedAtStartIsNotRetried(t *testing.T) {
	var starts atomic.Int32
	s := poolStorage(t, Config{}, func(ctx context.Context, a *account) error {
		starts.Add(1)
		return tgerr.New(400, "ACCESS_TOKEN_INVALID") // bot import rejected
	})
	ctx := context.Background()
	for range 3 {
		if _, err := s.Self(ctx, testAcct); !errors.Is(err, tg.ErrAuthRevoked) {
			t.Fatalf("Self: %v, want ErrAuthRevoked", err)
		}
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("started %d times, want 1 (no re-import storm)", got)
	}
}

func TestPoolFailedStartIsRetriedFresh(t *testing.T) {
	var starts atomic.Int32
	gate := make(chan struct{})
	s := poolStorage(t, Config{}, func(ctx context.Context, a *account) error {
		if starts.Add(1) == 1 {
			<-gate
			return errors.New("dial failed")
		}
		a.api = tdtg.NewClient(selfInvoker())
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := s.Self(ctx, testAcct); done <- err }()
	waitFor(t, "first start", func() bool { return starts.Load() == 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Self: %v", err)
	}
	close(gate) // the start fails with no caller waiting
	waitFor(t, "failed start dropped", func() bool { return !s.hasAccount(testAcct) })
	if _, err := s.Self(context.Background(), testAcct); err != nil {
		t.Fatalf("Self after a failed start: %v, want a fresh start", err)
	}
}

// TestOldGenerationCannotRevokeReplacement: after Forget (new credentials),
// an auth-loss error of a call still running on the old client, and a late
// OnAuthLost callback of the old client, leave the new client alone.
func TestOldGenerationCannotRevokeReplacement(t *testing.T) {
	var (
		mu      sync.Mutex
		started []*account
	)
	gate := make(chan struct{})
	s := poolStorage(t, Config{}, func(ctx context.Context, a *account) error {
		mu.Lock()
		first := len(started) == 0
		started = append(started, a)
		mu.Unlock()
		if first {
			a.api = tdtg.NewClient(telegram.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
				<-gate
				return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
			}))
		} else {
			a.api = tdtg.NewClient(selfInvoker())
		}
		return nil
	})
	ctx := context.Background()
	old := make(chan error, 1)
	go func() { _, err := s.Self(ctx, testAcct); old <- err }()
	waitFor(t, "call on the old client in flight", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		a := s.accounts[testAcct]
		return a != nil && a.inflight == 1 && a.api != nil
	})
	s.Forget(testAcct)
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatalf("Self on the new client: %v", err)
	}
	close(gate)
	if err := <-old; !errors.Is(err, tg.ErrAuthRevoked) {
		t.Fatalf("call on the old client: %v, want its own ErrAuthRevoked", err)
	}
	mu.Lock()
	oldClient := started[0]
	mu.Unlock()
	_ = s.clientOptions(oldClient, Credentials{}, nil).OnAuthLost(ctx, errors.New("old client: auth lost"))
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatalf("Self after the old client lost its authorization: %v, want the new client unaffected", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(started) != 2 {
		t.Fatalf("started %d clients, want 2", len(started))
	}
}

// savedSessions is a CredentialSource that records the sessions saved.
type savedSessions struct {
	mu    sync.Mutex
	saved []string
}

func (c *savedSessions) Credentials(context.Context, tg.AccountID) (Credentials, error) {
	return Credentials{}, nil
}

func (c *savedSessions) SaveSession(_ context.Context, _ tg.AccountID, b []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saved = append(c.saved, string(b))
	return nil
}

// TestOldGenerationSessionSaveIsDropped: once Forget returns, a session
// update of the old client (an auth key or DC change gotd stores late) no
// longer reaches the credential source, where it would overwrite the
// imported credentials; the new client's updates do.
func TestOldGenerationSessionSaveIsDropped(t *testing.T) {
	creds := &savedSessions{}
	var latest atomic.Pointer[account]
	s := New(Config{}, creds, nil)
	t.Cleanup(func() { _ = s.Close() })
	s.connect = func(ctx context.Context, a *account) error {
		a.api = tdtg.NewClient(selfInvoker())
		latest.Store(a)
		return nil
	}
	ctx := context.Background()
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatal(err)
	}
	oldStore := s.clientOptions(latest.Load(), Credentials{}, nil).SessionStorage
	if err := oldStore.StoreSession(ctx, []byte("old")); err != nil {
		t.Fatal(err)
	}
	s.Forget(testAcct)
	if err := oldStore.StoreSession(ctx, []byte("old, late")); err != nil {
		t.Fatalf("late save of the old client: %v, want it dropped quietly", err)
	}
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatal(err)
	}
	if err := s.clientOptions(latest.Load(), Credentials{}, nil).SessionStorage.StoreSession(ctx, []byte("new")); err != nil {
		t.Fatal(err)
	}
	creds.mu.Lock()
	defer creds.mu.Unlock()
	if want := []string{"old", "new"}; !slices.Equal(creds.saved, want) {
		t.Fatalf("saved sessions %q, want %q", creds.saved, want)
	}
}

// TestReplacementWaitsForOldClientShutdown: after Forget, the account's
// next client starts only once the old one has shut down, so two clients
// of one account never run at once.
func TestReplacementWaitsForOldClientShutdown(t *testing.T) {
	var starts atomic.Int32
	closing := make(chan struct{})
	s := poolStorage(t, Config{}, func(ctx context.Context, a *account) error {
		if starts.Add(1) == 1 {
			a.closeFn = func() error { <-closing; return nil }
		}
		a.api = tdtg.NewClient(selfInvoker())
		return nil
	})
	ctx := context.Background()
	if _, err := s.Self(ctx, testAcct); err != nil {
		t.Fatal(err)
	}
	s.Forget(testAcct)
	done := make(chan error, 1)
	go func() { _, err := s.Self(ctx, testAcct); done <- err }()
	time.Sleep(50 * time.Millisecond)
	if n := starts.Load(); n != 1 {
		t.Errorf("new client started while the old one was still shutting down (%d starts)", n)
	}
	close(closing)
	if err := <-done; err != nil {
		t.Fatalf("Self after the old client shut down: %v", err)
	}
	if n := starts.Load(); n != 2 {
		t.Fatalf("started %d clients, want 2", n)
	}
}

type blockedSessionSave struct {
	savedSessions
	entered, release chan struct{}
}

func (c *blockedSessionSave) SaveSession(ctx context.Context, id tg.AccountID, b []byte) error {
	close(c.entered)
	<-c.release
	return c.savedSessions.SaveSession(ctx, id, b)
}

func TestSessionWriteDoesNotBlockOtherAccounts(t *testing.T) {
	c := &blockedSessionSave{entered: make(chan struct{}), release: make(chan struct{})}
	s := New(Config{}, c, nil)
	defer s.Close()
	release := sync.OnceFunc(func() { close(c.release) })
	defer release()
	s.connect = func(ctx context.Context, a *account) error { a.api = tdtg.NewClient(selfInvoker()); return nil }
	a, err := s.acquire(t.Context(), testAcct)
	if err != nil {
		t.Fatal(err)
	}
	s.release(a)
	store := s.clientOptions(a, Credentials{}, nil).SessionStorage
	saved := make(chan error, 1)
	go func() { saved <- store.StoreSession(t.Context(), []byte("old")) }()
	<-c.entered
	other := make(chan error, 1)
	go func() { _, err := s.Self(t.Context(), testAcct+1); other <- err }()
	select {
	case err := <-other:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("unrelated account blocked by session persistence")
	}
	forgotten := make(chan struct{})
	go func() { s.Forget(testAcct); close(forgotten) }()
	select {
	case <-forgotten:
		t.Fatal("Forget returned before in-flight write finished")
	case <-time.After(30 * time.Millisecond):
	}
	release()
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	<-forgotten
	if err := store.StoreSession(t.Context(), []byte("late")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.saved, []string{"old"}) {
		t.Fatal(c.saved)
	}
}
