package gotd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/pool"
	"github.com/gotd/td/telegram"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func TestMapErr(t *testing.T) {
	other := errors.New("boom")
	cases := []struct {
		name string
		in   error
		want error // nil: mapErr must return nil
		wait int   // >0: want tg.FloodWait{wait}
	}{
		{"nil", nil, nil, 0},
		{"flood wait", tgerr.New(420, "FLOOD_WAIT_38"), nil, 38},
		{"premium flood wait", tgerr.New(420, "FLOOD_PREMIUM_WAIT_7"), nil, 7},
		{"wrapped flood wait", fmt.Errorf("invoke: %w", tgerr.New(420, "FLOOD_WAIT_12")), nil, 12},
		{"channel private", tgerr.New(400, "CHANNEL_PRIVATE"), tg.ErrForbidden, 0},
		{"admin required", tgerr.New(400, "CHAT_ADMIN_REQUIRED"), tg.ErrForbidden, 0},
		{"write forbidden", tgerr.New(403, "CHAT_WRITE_FORBIDDEN"), tg.ErrForbidden, 0},
		{"banned", tgerr.New(400, "USER_BANNED_IN_CHANNEL"), tg.ErrForbidden, 0},
		{"message id invalid", tgerr.New(400, "MESSAGE_ID_INVALID"), tg.ErrNotFound, 0},
		{"key unregistered", tgerr.New(401, "AUTH_KEY_UNREGISTERED"), tg.ErrAuthRevoked, 0},
		{"key duplicated", tgerr.New(406, "AUTH_KEY_DUPLICATED"), tg.ErrAuthRevoked, 0},
		{"session revoked", tgerr.New(401, "SESSION_REVOKED"), tg.ErrAuthRevoked, 0},
		{"user deactivated", tgerr.New(401, "USER_DEACTIVATED"), tg.ErrAuthRevoked, 0},
		{"user deactivated ban", tgerr.New(401, "USER_DEACTIVATED_BAN"), tg.ErrAuthRevoked, 0},
		{"wrapped revoked", fmt.Errorf("call: %w", tgerr.New(401, "SESSION_REVOKED")), tg.ErrAuthRevoked, 0},
		{"file parts invalid", tgerr.New(400, "FILE_PARTS_INVALID"), tg.ErrUploadIncomplete, 0},
		{"file part missing", tgerr.New(400, "FILE_PART_3_MISSING"), tg.ErrUploadIncomplete, 0},
		{"not modified", tgerr.New(400, "MESSAGE_NOT_MODIFIED"), nil, 0},
		{"canceled", fmt.Errorf("rpc: %w", context.Canceled), context.Canceled, 0},
		{"unknown rpc error", tgerr.New(400, "MESSAGE_EMPTY"), nil, -1},
		{"other error", other, other, 0},
		{"already mapped", fmt.Errorf("channel 5: %w", tg.ErrForbidden), tg.ErrForbidden, 0},
		{"random id duplicate", tgerr.New(500, "RANDOM_ID_DUPLICATE"), tg.ErrOutcomeUnknown, 0},
		{"bot token invalid", tgerr.New(400, "ACCESS_TOKEN_INVALID"), tg.ErrAuthRevoked, 0},
		{"bot token expired", tgerr.New(400, "ACCESS_TOKEN_EXPIRED"), tg.ErrAuthRevoked, 0},
	}
	for _, c := range cases {
		got := mapErr(c.in)
		switch {
		case c.wait > 0:
			var fw tg.FloodWait
			if !errors.As(got, &fw) || fw.Seconds != c.wait {
				t.Errorf("%s: mapErr = %v, want tg.FloodWait{%d}", c.name, got, c.wait)
			}
		case c.wait < 0:
			// Unknown RPC errors stay errors and keep the RPC error.
			if got == nil || !tgerr.Is(got, "MESSAGE_EMPTY") {
				t.Errorf("%s: mapErr = %v, want an error keeping MESSAGE_EMPTY", c.name, got)
			}
		case c.want == nil:
			if got != nil {
				t.Errorf("%s: mapErr = %v, want nil", c.name, got)
			}
		default:
			if !errors.Is(got, c.want) {
				t.Errorf("%s: mapErr = %v, want %v", c.name, got, c.want)
			}
		}
	}
}

func TestMapErrKeepsContext(t *testing.T) {
	s := New(Config{}, nil, nil)
	defer s.Close()
	a := &account{id: testAcct}
	for _, c := range []struct {
		rpc  string
		want error
	}{
		{"CHAT_WRITE_FORBIDDEN", tg.ErrForbidden},
		{"MESSAGE_ID_INVALID", tg.ErrNotFound},
		{"FILE_PARTS_INVALID", tg.ErrUploadIncomplete},
		{"RANDOM_ID_DUPLICATE", tg.ErrOutcomeUnknown},
	} {
		err := mapErr(s.channelErr(a, 5, tgerr.New(403, c.rpc)))
		if !errors.Is(err, c.want) || !strings.Contains(err.Error(), "channel 5") || !tgerr.Is(err, c.rpc) {
			t.Errorf("%s: mapErr = %v, want %v keeping \"channel 5\" and the RPC error", c.rpc, err, c.want)
		}
	}
}

// countingInvoker returns the errors in errs in turn (nil once they run out)
// and counts calls.
type countingInvoker struct {
	errs  []error
	calls int
}

func (c *countingInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	c.calls++
	if len(c.errs) == 0 {
		return nil
	}
	err := c.errs[0]
	c.errs = c.errs[1:]
	return err
}

// fakeSleep records sleeps without waiting.
type fakeSleep struct{ slept []time.Duration }

func (f *fakeSleep) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.slept = append(f.slept, d)
	return nil
}

func invokeThrough(m telegram.Middleware, next tdtg.Invoker) error {
	return m.Handle(next).Invoke(context.Background(), &tdtg.HelpGetConfigRequest{}, &tdtg.Config{})
}

func TestFloodWaitAbsorbsShortWaits(t *testing.T) {
	next := &countingInvoker{errs: []error{tgerr.New(420, "FLOOD_WAIT_3")}}
	fs := &fakeSleep{}
	if err := invokeThrough(floodWaitMiddleware(5*time.Second, fs.sleep), next); err != nil {
		t.Fatalf("invoke: %v, want nil after absorbing FLOOD_WAIT_3", err)
	}
	if next.calls != 2 {
		t.Fatalf("calls = %d, want 2 (one retry)", next.calls)
	}
	if len(fs.slept) != 1 || fs.slept[0] < 3*time.Second || fs.slept[0] > 5*time.Second {
		t.Fatalf("slept %v, want one sleep of 3s..5s", fs.slept)
	}
}

func TestFloodWaitReturnsLongWaits(t *testing.T) {
	next := &countingInvoker{errs: []error{tgerr.New(420, "FLOOD_WAIT_38")}}
	fs := &fakeSleep{}
	err := invokeThrough(floodWaitMiddleware(5*time.Second, fs.sleep), next)
	var fw tg.FloodWait
	if !errors.As(mapErr(err), &fw) || fw.Seconds != 38 {
		t.Fatalf("invoke: %v, want FLOOD_WAIT_38 (tg.FloodWait{38} after mapErr)", err)
	}
	if next.calls != 1 || len(fs.slept) != 0 {
		t.Fatalf("calls = %d, sleeps = %v; want 1 call and no sleep", next.calls, fs.slept)
	}
}

func TestFloodWaitGivesUpAfterRepeatedWaits(t *testing.T) {
	fw := tgerr.New(420, "FLOOD_WAIT_1")
	next := &countingInvoker{errs: []error{fw, fw, fw, fw, fw, fw, fw, fw}}
	fs := &fakeSleep{}
	err := invokeThrough(floodWaitMiddleware(5*time.Second, fs.sleep), next)
	if !tgerr.Is(err, tgerr.ErrFloodWait) {
		t.Fatalf("invoke: %v, want the flood wait returned after repeated waits", err)
	}
	if next.calls != maxFloodAbsorbs+1 {
		t.Fatalf("calls = %d, want %d", next.calls, maxFloodAbsorbs+1)
	}
}

func TestRetryTransientErrors(t *testing.T) {
	next := &countingInvoker{errs: []error{pool.ErrConnDead, io.ErrUnexpectedEOF, tgerr.New(500, "RPC_CALL_FAIL")}}
	fs := &fakeSleep{}
	if err := invokeThrough(retryMiddleware(fs.sleep), next); err != nil {
		t.Fatalf("invoke: %v, want nil after retries", err)
	}
	if next.calls != 4 {
		t.Fatalf("calls = %d, want 4", next.calls)
	}

	// Permanent errors and FLOOD_WAIT are not retried.
	for _, perm := range []error{tgerr.New(400, "MESSAGE_ID_INVALID"), tgerr.New(420, "FLOOD_WAIT_9"), context.Canceled} {
		next := &countingInvoker{errs: []error{perm}}
		if err := invokeThrough(retryMiddleware(fs.sleep), next); !errors.Is(err, perm) || next.calls != 1 {
			t.Errorf("%v: err = %v after %d calls, want it returned after 1 call", perm, err, next.calls)
		}
	}

	// Sends and channel creation are not idempotent: never retried.
	for _, req := range []bin.Encoder{
		&tdtg.ChannelsCreateChannelRequest{},
		&tdtg.MessagesSendMessageRequest{},
		&tdtg.MessagesSendMediaRequest{},
		&tdtg.MessagesSendMultiMediaRequest{},
		&tdtg.MessagesForwardMessagesRequest{},
	} {
		next := &countingInvoker{errs: []error{pool.ErrConnDead}}
		err := retryMiddleware(fs.sleep).Handle(next).Invoke(context.Background(), req, &tdtg.Updates{})
		if !errors.Is(err, pool.ErrConnDead) || next.calls != 1 {
			t.Errorf("%T: err = %v after %d calls, want ErrConnDead after 1 call", req, err, next.calls)
		}
	}

	// Retries stop after maxRetries.
	var dead []error
	for range maxRetries + 2 {
		dead = append(dead, pool.ErrConnDead)
	}
	next = &countingInvoker{errs: dead}
	if err := invokeThrough(retryMiddleware(fs.sleep), next); !errors.Is(err, pool.ErrConnDead) || next.calls != maxRetries+1 {
		t.Fatalf("err = %v after %d calls, want ErrConnDead after %d calls", err, next.calls, maxRetries+1)
	}
}

func TestBucketExemptsFileParts(t *testing.T) {
	fs := &fakeSleep{}
	b := newBucket(1, 1)
	b.sleep = fs.sleep
	next := &countingInvoker{}
	h := b.Handle(next)
	ctx := context.Background()
	for range 3 {
		for _, req := range []bin.Encoder{&tdtg.UploadSaveBigFilePartRequest{}, &tdtg.UploadGetFileRequest{}} {
			if err := h.Invoke(ctx, req, &tdtg.BoolBox{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(fs.slept) != 0 {
		t.Fatalf("file part calls slept %v, want them exempt", fs.slept)
	}
	for range 2 {
		if err := h.Invoke(ctx, &tdtg.HelpGetConfigRequest{}, &tdtg.Config{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(fs.slept) != 1 {
		t.Fatalf("other calls slept %v, want one wait after the burst of 1", fs.slept)
	}
}

func TestRateLimitConfig(t *testing.T) {
	s := New(Config{}, nil, nil)
	defer s.Close()
	if s.cfg.RequestsPerSecond != 25 || s.cfg.Burst != 25 {
		t.Fatalf("defaults = %v/s burst %d, want 25/s burst 25", s.cfg.RequestsPerSecond, s.cfg.Burst)
	}
	s2 := New(Config{RequestsPerSecond: 5}, nil, nil)
	defer s2.Close()
	if s2.cfg.Burst != 5 {
		t.Fatalf("burst = %d, want RequestsPerSecond (5) by default", s2.cfg.Burst)
	}
}

func TestProxyErrorsHideCredentials(t *testing.T) {
	secrets := []string{"alice", "hunter2", "s3cr3t", "token="}
	for i, c := range []struct {
		proxy string
		name  string // the proxy as errors may name it; "" if unparsable
	}{
		{"socks5://alice:hunter2@[bad", ""},
		{"http://alice:hunter2@proxy.example:1080", "http://proxy.example:1080"},
		{"http://alice:hunter2@proxy.example:1080/?token=s3cr3t", "http://proxy.example:1080"},
		{"https://alice@proxy.example:8443/path?token=s3cr3t#frag", "https://proxy.example:8443"},
	} {
		s := New(Config{Proxy: c.proxy}, nil, nil)
		_, err := s.resolver()
		s.Close()
		if err == nil {
			t.Errorf("proxy %d: no error", i)
			continue
		}
		for _, sec := range secrets {
			if strings.Contains(err.Error(), sec) {
				t.Errorf("proxy error %q leaks %q (userinfo or query)", err, sec)
			}
		}
		if c.name != "" && !strings.Contains(err.Error(), c.name) {
			t.Errorf("proxy error %q does not name the proxy as %s", err, c.name)
		}
	}
	// A valid SOCKS5 URL with credentials and a query works.
	s := New(Config{Proxy: "socks5://alice:hunter2@proxy.example:1080?token=s3cr3t"}, nil, nil)
	defer s.Close()
	if _, err := s.resolver(); err != nil {
		t.Fatalf("valid socks5 proxy: %v", err)
	}
}

func TestTokenBucket(t *testing.T) {
	fs := &fakeSleep{}
	now := time.Unix(1000, 0)
	b := newBucket(10, 2) // 10/s, burst 2
	b.now = func() time.Time { return now }
	b.sleep = fs.sleep
	ctx := context.Background()
	for range 2 {
		if err := b.wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(fs.slept) != 0 {
		t.Fatalf("burst slept %v, want no sleep", fs.slept)
	}
	if err := b.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fs.slept) != 1 || fs.slept[0] != 100*time.Millisecond {
		t.Fatalf("slept %v, want [100ms] after the burst", fs.slept)
	}
	now = now.Add(time.Second) // refills, capped at the burst
	fs.slept = nil
	for range 2 {
		if err := b.wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(fs.slept) != 0 {
		t.Fatalf("slept %v after refill, want none", fs.slept)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := b.wait(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait with canceled ctx: %v", err)
	}
}

func TestPremiumFloodWaitRetainsRPCType(t *testing.T) {
	err := mapErr(fmt.Errorf("account 2: %w", tgerr.New(420, "FLOOD_PREMIUM_WAIT_7")))
	var wait tg.FloodWait
	if !errors.As(err, &wait) || wait.RetryDelay() != 7*time.Second ||
		!strings.Contains(err.Error(), "FLOOD_PREMIUM_WAIT_7") || !strings.Contains(err.Error(), "account 2") {
		t.Fatalf("lost flood wait type, context, or delay: %v", err)
	}
}
