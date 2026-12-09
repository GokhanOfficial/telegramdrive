package tg_test

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

const (
	probeAcct = tg.AccountID(1)
	probeChat = int64(4242)
)

// channelWith returns a fake whose probe channel holds messages 1..n minus
// the deleted ids.
func channelWith(t *testing.T, n int, deleted ...int) *fake.Storage {
	t.Helper()
	ctx := context.Background()
	s := fake.New(fake.Options{})
	for range n {
		if _, err := s.SendText(ctx, probeAcct, tg.Peer{ChannelID: probeChat}, "m"); err != nil {
			t.Fatal(err)
		}
	}
	for len(deleted) > 0 {
		batch := deleted[:min(len(deleted), tg.MaxDeleteIDs)]
		deleted = deleted[len(batch):]
		if err := s.DeleteMessages(ctx, probeAcct, probeChat, batch); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func idRange(from, to int) []int {
	var out []int
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

var probePeer = tg.Peer{ChannelID: probeChat}

// probeCalls runs ProbeTopMessageID and counts the fake's calls during it.
func probeCalls(t *testing.T, s *fake.Storage) (top int, calls map[string]int, err error) {
	t.Helper()
	before := s.Stats().Calls
	top, err = tg.ProbeTopMessageID(context.Background(), s, probeAcct, probePeer)
	calls = s.Stats().Calls
	for op, n := range before {
		calls[op] -= n
	}
	return top, calls, err
}

// probe is probeCalls for a probe that must be exact.
func probe(t *testing.T, s *fake.Storage) (top int, calls map[string]int) {
	t.Helper()
	top, calls, err := probeCalls(t, s)
	if err != nil {
		t.Fatalf("ProbeTopMessageID: %v", err)
	}
	return top, calls
}

// probeForbidden probes as an account that may not post, which takes the
// GetMessages fallback: its result is approximate, and says so.
func probeForbidden(t *testing.T, s *fake.Storage) (top int, calls map[string]int) {
	t.Helper()
	s.FailNext("SendText", tg.ErrForbidden)
	top, calls, err := probeCalls(t, s)
	if !errors.Is(err, tg.ErrProbeApproximate) {
		t.Fatalf("ProbeTopMessageID by an account that may not post: err = %v, want ErrProbeApproximate", err)
	}
	return top, calls
}

func TestProbeTopMessageIDIsExact(t *testing.T) {
	cases := []struct {
		name    string
		n       int
		deleted []int
		want    int
	}{
		{"empty channel", 0, nil, 0},
		{"5000 messages", 5000, nil, 5000},
		{"long deleted run", 5000, idRange(300, 4900), 5000},
		{"newest messages deleted", 900, idRange(651, 900), 900}, // ids are never reused
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := channelWith(t, c.n, c.deleted...)
			top, calls := probe(t, s)
			if top != c.want {
				t.Fatalf("top = %d, want %d", top, c.want)
			}
			if calls["GetMessages"] != 0 {
				t.Fatalf("used %d GetMessages calls, want none when posting is allowed", calls["GetMessages"])
			}
			// The probe message is gone, and it took exactly the next id.
			if got, _ := s.GetMessages(context.Background(), probeAcct, probeChat, []int{top + 1}); len(got) != 0 {
				t.Fatalf("probe message %d still exists: %+v", top+1, got)
			}
			m, err := s.SendText(context.Background(), probeAcct, probePeer, "next")
			if err != nil || m.Ref.MessageID != top+2 {
				t.Fatalf("next message = %+v, %v; want id %d", m.Ref, err, top+2)
			}
		})
	}
}

func TestProbeTopMessageIDReportsFailedDelete(t *testing.T) {
	s := channelWith(t, 10)
	injected := errors.New("delete failed")
	s.FailNext("DeleteMessages", injected)
	if _, err := tg.ProbeTopMessageID(context.Background(), s, probeAcct, probePeer); !errors.Is(err, injected) {
		t.Fatalf("err = %v, want the delete error", err)
	}
}

func TestProbeTopMessageIDDeletesProbeAfterCancel(t *testing.T) {
	s := &cancelingStorage{Storage: channelWith(t, 10)}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	if top, err := tg.ProbeTopMessageID(ctx, s, probeAcct, probePeer); err != nil || top != 10 {
		t.Fatalf("ProbeTopMessageID = %d, %v; want 10, nil", top, err)
	}
	if got, _ := s.GetMessages(context.Background(), probeAcct, probeChat, []int{11}); len(got) != 0 {
		t.Fatal("probe message left behind after the context was canceled")
	}
}

func TestProbeTopMessageIDReturnsSendErrors(t *testing.T) {
	s := channelWith(t, 10)
	s.FailNext("SendText", tg.FloodWait{Seconds: 9})
	before := s.Stats().Calls["GetMessages"]
	_, err := tg.ProbeTopMessageID(context.Background(), s, probeAcct, probePeer)
	if fw := (tg.FloodWait{}); !errors.As(err, &fw) || fw.Seconds != 9 {
		t.Fatalf("err = %v, want FloodWait{9}", err)
	}
	if s.Stats().Calls["GetMessages"] != before {
		t.Fatal("a FloodWait fell back to the GetMessages search")
	}
}

func TestProbeFallbackWhenForbidden(t *testing.T) {
	cases := []struct {
		name    string
		n       int
		deleted []int
		want    int
	}{
		{"empty channel", 0, nil, 0},
		{"one message", 1, nil, 1},
		{"hole wider than a window", 1000, idRange(300, 700), 1000},
		{"newest messages deleted", 900, idRange(651, 900), 650},
		{"oldest messages deleted", 130, idRange(1, 8), 130},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := channelWith(t, c.n, c.deleted...)
			top, calls := probeForbidden(t, s)
			if top != c.want {
				t.Fatalf("top = %d, want %d", top, c.want)
			}
			if calls["DeleteMessages"] != 0 || calls["GetMessages"] == 0 {
				t.Fatalf("calls = %v, want a GetMessages search and no delete", calls)
			}
		})
	}
}

func TestProbeFallbackIsCheap(t *testing.T) {
	top, calls := probeForbidden(t, channelWith(t, 5000))
	if top != 5000 {
		t.Fatalf("top = %d, want 5000", top)
	}
	if calls["GetMessages"] > 40 {
		t.Fatalf("used %d GetMessages calls, want at most 40", calls["GetMessages"])
	}
}

func TestProbeFallbackBatchesAtMostMaxIDs(t *testing.T) {
	f := channelWith(t, 3000)
	f.FailNext("SendText", tg.ErrForbidden)
	s := &recordingStorage{Storage: f}
	if _, err := tg.ProbeTopMessageID(context.Background(), s, probeAcct, probePeer); !errors.Is(err, tg.ErrProbeApproximate) {
		t.Fatalf("err = %v, want ErrProbeApproximate", err)
	}
	if len(s.batches) == 0 {
		t.Fatal("fallback made no GetMessages calls")
	}
	for _, n := range s.batches {
		if n < 1 || n > 100 {
			t.Fatalf("GetMessages called with %d ids, want 1..100", n)
		}
	}
}

func TestProbeFallbackReturnsErrors(t *testing.T) {
	s := channelWith(t, 10)
	s.FailNext("SendText", tg.ErrForbidden)
	s.FailNext("GetMessages", tg.FloodWait{Seconds: 9})
	_, err := tg.ProbeTopMessageID(context.Background(), s, probeAcct, probePeer)
	if fw := (tg.FloodWait{}); !errors.As(err, &fw) || fw.Seconds != 9 {
		t.Fatalf("err = %v, want FloodWait{9}", err)
	}
	if errors.Is(err, tg.ErrProbeApproximate) {
		t.Fatalf("err = %v: a failed search is not an approximate result", err)
	}
}

// TestProbeMessagesCarryAUniqueMarker: the probe text is recognizable
// (IsProbeText), so a probe left behind by a failed delete can be found and
// told apart from user content, and two probes differ.
func TestProbeMessagesCarryAUniqueMarker(t *testing.T) {
	s := &textRecorder{Storage: channelWith(t, 3)}
	for range 2 {
		if _, err := tg.ProbeTopMessageID(context.Background(), s, probeAcct, probePeer); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.texts) != 2 {
		t.Fatalf("probes sent %d texts, want 2", len(s.texts))
	}
	marker := regexp.MustCompile(`^#tgdprobe [0-9a-f]{16}$`)
	for _, text := range s.texts {
		if !marker.MatchString(text) || !tg.IsProbeText(text) {
			t.Fatalf("probe text %q, want #tgdprobe and 16 hex digits, recognized by IsProbeText", text)
		}
	}
	if s.texts[0] == s.texts[1] {
		t.Fatalf("two probes sent the same text %q", s.texts[0])
	}
	for _, text := range []string{"#tgdprobe", "#tgdprobe 0123", "#tgdprobe 0123456789abcdeg", "x #tgdprobe 0123456789abcdef", "#tgdprobe 0123456789ABCDEF"} {
		if tg.IsProbeText(text) {
			t.Errorf("IsProbeText(%q) = true", text)
		}
	}
}

// TestProbeDeleteHasItsOwnTimeout: the detached delete of the probe does not
// inherit the caller's cancellation, but it is bounded on its own.
func TestProbeDeleteHasItsOwnTimeout(t *testing.T) {
	s := &deleteDeadline{Storage: channelWith(t, 3)}
	start := time.Now()
	if _, err := tg.ProbeTopMessageID(context.Background(), s, probeAcct, probePeer); err != nil {
		t.Fatal(err)
	}
	if !s.ok {
		t.Fatal("probe delete ran without a deadline")
	}
	if d := s.deadline.Sub(start); d < 29*time.Second || d > 31*time.Second {
		t.Fatalf("probe delete deadline %v after the start, want about 30s", d)
	}
}

// textRecorder records the texts sent.
type textRecorder struct {
	*fake.Storage
	texts []string
}

func (r *textRecorder) SendText(ctx context.Context, acct tg.AccountID, peer tg.Peer, text string) (tg.Message, error) {
	r.texts = append(r.texts, text)
	return r.Storage.SendText(ctx, acct, peer, text)
}

// deleteDeadline records the deadline of the DeleteMessages context.
type deleteDeadline struct {
	*fake.Storage
	deadline time.Time
	ok       bool
}

func (d *deleteDeadline) DeleteMessages(ctx context.Context, acct tg.AccountID, channel int64, ids []int) error {
	d.deadline, d.ok = ctx.Deadline()
	return d.Storage.DeleteMessages(ctx, acct, channel, ids)
}

// cancelingStorage cancels the probe's context as soon as the probe message
// is posted.
type cancelingStorage struct {
	*fake.Storage
	cancel context.CancelFunc
}

func (c *cancelingStorage) SendText(ctx context.Context, acct tg.AccountID, peer tg.Peer, text string) (tg.Message, error) {
	m, err := c.Storage.SendText(ctx, acct, peer, text)
	c.cancel()
	return m, err
}

// recordingStorage records the batch size of every GetMessages call.
type recordingStorage struct {
	*fake.Storage
	batches []int
}

func (r *recordingStorage) GetMessages(ctx context.Context, acct tg.AccountID, channel int64, ids []int) ([]tg.Message, error) {
	r.batches = append(r.batches, len(ids))
	return r.Storage.GetMessages(ctx, acct, channel, ids)
}
