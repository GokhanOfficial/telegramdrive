package gotd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	tdtg "github.com/gotd/td/tg"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/tgtest"
)

// tracker deletes the messages a live test created when it ends.
type tracker struct {
	s     *Storage
	acct  tg.AccountID
	peer  tg.Peer
	ids   []int
	token string
}

func track(t *testing.T, s *Storage, acct tg.AccountID, peer tg.Peer) *tracker {
	tr := &tracker{s: s, acct: acct, peer: peer}
	t.Cleanup(func() {
		if len(tr.ids) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.DeleteMessages(ctx, acct, peer.ChannelID, tr.ids); err != nil {
			t.Errorf("cleanup: delete messages %v: %v", tr.ids, err)
			return
		}
		t.Logf("cleanup: deleted messages %v", tr.ids)
	})
	return tr
}

func (tr *tracker) add(ids ...int) { tr.ids = append(tr.ids, ids...) }

func TestLiveSelf(t *testing.T) {
	s, bot, user, _ := liveEnv(t)
	ctx := context.Background()
	b, err := s.Self(ctx, bot)
	if err != nil {
		t.Fatalf("bot Self: %v", err)
	}
	if !b.Bot || b.ID == 0 {
		t.Fatalf("bot Self = %+v, want a bot", b)
	}
	t.Logf("bot: id set, username %q, Bot=%v", b.Username, b.Bot)
	u, err := s.Self(ctx, user)
	if err != nil {
		t.Fatalf("user Self: %v", err)
	}
	if u.Bot || u.ID == 0 {
		t.Fatalf("user Self: Bot=%v, id set %v; want a user", u.Bot, u.ID != 0)
	}
	t.Logf("user: Premium=%v", u.Premium)
}

func TestLiveTextMessages(t *testing.T) {
	s, bot, user, peer := liveEnv(t)
	for _, c := range []struct {
		name string
		acct tg.AccountID
	}{{"bot", bot}, {"user", user}} {
		t.Run(c.name, func(t *testing.T) { liveTextMessages(t, s, c.acct, peer) })
	}
}

func liveTextMessages(t *testing.T, s *Storage, acct tg.AccountID, peer tg.Peer) {
	ctx := context.Background()
	tr := track(t, s, acct, peer)

	text := fmt.Sprintf("tgd live test %d v1", time.Now().UnixNano())
	m, err := s.SendText(ctx, acct, peer, text)
	if err != nil {
		t.Fatalf("SendText: %v", err)
	}
	tr.add(m.Ref.MessageID)
	if m.Ref.Channel != peer.ChannelID || m.Ref.MessageID <= 0 || m.Date.IsZero() || m.Text != text || m.HasDocument {
		t.Fatalf("SendText = %+v", m)
	}
	t.Logf("sent message %d", m.Ref.MessageID)

	got, err := s.GetMessages(ctx, acct, peer.ChannelID, []int{m.Ref.MessageID, m.Ref.MessageID + 1000})
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(got) != 1 || got[0].Ref != m.Ref || got[0].Text != text || !got[0].Date.Equal(m.Date) {
		t.Fatalf("GetMessages = %+v, want [%+v]", got, m)
	}

	v2 := text[:len(text)-2] + "v2"
	if err := s.EditText(ctx, acct, m.Ref, v2); err != nil {
		t.Fatalf("EditText: %v", err)
	}
	if err := s.EditText(ctx, acct, m.Ref, v2); err != nil {
		t.Fatalf("EditText to the same text (MESSAGE_NOT_MODIFIED): %v", err)
	}
	if got, err := s.GetMessages(ctx, acct, peer.ChannelID, []int{m.Ref.MessageID}); err != nil || len(got) != 1 || got[0].Text != v2 {
		t.Fatalf("GetMessages after edit = %+v, %v; want text %q", got, err, v2)
	}
	missing := tg.MessageRef{Channel: peer.ChannelID, MessageID: m.Ref.MessageID + 1000}
	if err := s.EditText(ctx, acct, missing, "x"); !errors.Is(err, tg.ErrNotFound) {
		t.Errorf("EditText of a missing message: %v, want ErrNotFound", err)
	}
	if _, err := s.SendText(ctx, acct, peer, ""); err == nil {
		t.Error("SendText with empty text succeeded")
	}

	if err := s.Pin(ctx, acct, m.Ref); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	// A pin posts a service message; find it to delete it too.
	after := []int{m.Ref.MessageID + 1, m.Ref.MessageID + 2, m.Ref.MessageID + 3}
	if next, err := s.GetMessages(ctx, acct, peer.ChannelID, after); err != nil {
		t.Errorf("GetMessages after pin: %v", err)
	} else {
		for _, n := range next {
			if !n.HasDocument && n.Text == "" {
				tr.add(n.Ref.MessageID)
				t.Logf("pin service message %d", n.Ref.MessageID)
			}
		}
	}
	if err := s.Pin(ctx, acct, missing); !errors.Is(err, tg.ErrNotFound) {
		t.Errorf("Pin of a missing message: %v, want ErrNotFound", err)
	}

	if err := s.DeleteMessages(ctx, acct, peer.ChannelID, []int{m.Ref.MessageID}); err != nil {
		t.Fatalf("DeleteMessages: %v", err)
	}
	tr.ids = slices.DeleteFunc(tr.ids, func(id int) bool { return id == m.Ref.MessageID })
	if got, err := s.GetMessages(ctx, acct, peer.ChannelID, []int{m.Ref.MessageID}); err != nil || len(got) != 0 {
		t.Fatalf("GetMessages of the deleted message = %+v, %v; want none", got, err)
	}

	top, err := tg.ProbeTopMessageID(ctx, s, acct, peer)
	if err != nil {
		t.Fatalf("ProbeTopMessageID: %v", err)
	}
	if top < m.Ref.MessageID {
		t.Fatalf("ProbeTopMessageID = %d, want >= %d", top, m.Ref.MessageID)
	}
	t.Logf("ProbeTopMessageID = %d", top)
}

func TestLiveContractBot(t *testing.T) {
	s, bot, _, peer := liveEnv(t)
	liveContract(t, s, bot, peer)
}

func TestLiveContractUser(t *testing.T) {
	s, _, user, peer := liveEnv(t)
	liveContract(t, s, user, peer)
}

// liveContract runs tgtest.RunContract against real Telegram. Every subtest
// deletes the messages it created, also when it fails: the ids returned by
// sends, and every message from the first of them to a few ids past the
// last (pins post service messages). The fake-only Expirer case skips
// itself.
func liveContract(t *testing.T, s *Storage, acct tg.AccountID, peer tg.Peer) {
	// Bots may post only about 20 messages a minute in a channel: wait out
	// flood waits rather than fail. Set before the first call starts the
	// client.
	s.cfg.FloodWaitAbsorb = 2 * time.Minute
	tgtest.RunContract(t, func(t *testing.T) (tg.Storage, tg.AccountID, tg.Peer) {
		rec := &recordingStorage{Storage: s}
		start := time.Now()
		t.Cleanup(func() {
			t.Logf("subtest took %v; %s", time.Since(start).Round(time.Millisecond), rec.speeds())
			ids := rec.created()
			if len(ids) == 0 {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			var span []int
			for id := slices.Min(ids); id <= slices.Max(ids)+3 && len(span) < tg.MaxDeleteIDs; id++ {
				span = append(span, id)
			}
			if found, err := s.GetMessages(ctx, acct, peer.ChannelID, span); err != nil {
				t.Errorf("cleanup: GetMessages: %v (deleting recorded ids only)", err)
			} else {
				for _, m := range found {
					ids = append(ids, m.Ref.MessageID)
				}
			}
			slices.Sort(ids)
			ids = slices.Compact(ids)
			for len(ids) > 0 {
				n := min(len(ids), tg.MaxDeleteIDs)
				if err := s.DeleteMessages(ctx, acct, peer.ChannelID, ids[:n]); err != nil {
					t.Errorf("cleanup: delete messages %v: %v", ids[:n], err)
				} else {
					t.Logf("cleanup: deleted messages %v", ids[:n])
				}
				ids = ids[n:]
			}
		})
		return rec, acct, peer
	})
}

// recordingStorage records the ids of the messages sent through it, and
// the bytes and time of piece uploads and reads.
type recordingStorage struct {
	*Storage
	mu         sync.Mutex
	ids        []int
	up, down   int64
	upT, downT time.Duration
}

func (r *recordingStorage) SavePiece(ctx context.Context, acct tg.AccountID, uploadID int64, piece, totalPieces int, data []byte) error {
	start := time.Now()
	err := r.Storage.SavePiece(ctx, acct, uploadID, piece, totalPieces, data)
	if err == nil {
		r.mu.Lock()
		r.up += int64(len(data))
		r.upT += time.Since(start)
		r.mu.Unlock()
	}
	return err
}

func (r *recordingStorage) ReadRange(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	start := time.Now()
	b, err := r.Storage.ReadRange(ctx, acct, ref, offset, limit)
	if err == nil {
		r.mu.Lock()
		r.down += int64(len(b))
		r.downT += time.Since(start)
		r.mu.Unlock()
	}
	return b, err
}

// speeds describes the transfer rates seen, summing the time of each call
// (concurrent calls overlap, so the rates are per call stream).
func (r *recordingStorage) speeds() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	rate := func(n int64, d time.Duration) string {
		if n == 0 || d == 0 {
			return "-"
		}
		return fmt.Sprintf("%d KiB in %v (%.1f MiB/s)", n>>10, d.Round(time.Millisecond), float64(n)/(1<<20)/d.Seconds())
	}
	return "pieces " + rate(r.up, r.upT) + ", reads " + rate(r.down, r.downT)
}

func (r *recordingStorage) record(m tg.Message, err error) (tg.Message, error) {
	if err == nil {
		r.mu.Lock()
		r.ids = append(r.ids, m.Ref.MessageID)
		r.mu.Unlock()
	}
	return m, err
}

func (r *recordingStorage) created() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ids)
}

func (r *recordingStorage) SendDocument(ctx context.Context, acct tg.AccountID, peer tg.Peer, uploadID int64, totalPieces int, fileName, caption string) (tg.Message, error) {
	return r.record(r.Storage.SendDocument(ctx, acct, peer, uploadID, totalPieces, fileName, caption))
}

func (r *recordingStorage) CopyDocument(ctx context.Context, acct tg.AccountID, src tg.MessageRef, dst tg.Peer, caption string) (tg.Message, error) {
	return r.record(r.Storage.CopyDocument(ctx, acct, src, dst, caption))
}

func (r *recordingStorage) SendText(ctx context.Context, acct tg.AccountID, peer tg.Peer, text string) (tg.Message, error) {
	return r.record(r.Storage.SendText(ctx, acct, peer, text))
}

// TestLiveBotZeroAccessHash checks that Telegram accepts access hash 0 from
// a bot for a channel it is an admin of (the bot path of inputChannel).
func TestLiveBotZeroAccessHash(t *testing.T) {
	s, bot, _, peer := liveEnv(t)
	ctx := context.Background()
	err := s.do(ctx, bot, func(a *account) error {
		res, err := a.api.ChannelsGetChannels(ctx, []tdtg.InputChannelClass{&tdtg.InputChannel{ChannelID: peer.ChannelID}})
		if err != nil {
			return err
		}
		for _, ch := range res.GetChats() {
			if ch, ok := ch.(*tdtg.Channel); ok && ch.ID == peer.ChannelID {
				t.Logf("channels.getChannels with access hash 0: ok (min=%v, real hash returned=%v)", ch.Min, ch.AccessHash != 0)
				return nil
			}
		}
		return fmt.Errorf("channel not returned: %v", res)
	})
	if err != nil {
		t.Fatalf("bot channels.getChannels with access hash 0: %v", err)
	}
}
