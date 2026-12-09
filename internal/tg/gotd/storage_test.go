package gotd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const testAcct = tg.AccountID(7)

// step is one expected call of a scripted invoker: reply checks the request
// and returns the result or an error.
type step func(t *testing.T, in bin.Encoder) (bin.Encoder, error)

// scripted is a tg.Invoker that expects exactly the given calls, in order.
type scripted struct {
	t     *testing.T
	steps []step
}

func (s *scripted) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	s.t.Helper()
	if len(s.steps) == 0 {
		s.t.Errorf("unexpected call %T", in)
		return errors.New("unexpected call")
	}
	st := s.steps[0]
	s.steps = s.steps[1:]
	res, err := st(s.t, in)
	if err != nil {
		return err
	}
	var b bin.Buffer
	if err := res.Encode(&b); err != nil {
		return err
	}
	return out.Decode(&b)
}

// expect returns a step that checks the request type, runs check on it and
// replies with res.
func expect[T bin.Encoder](check func(t *testing.T, req T), res bin.Encoder) step {
	return func(t *testing.T, in bin.Encoder) (bin.Encoder, error) {
		t.Helper()
		req, ok := in.(T)
		if !ok {
			var want T
			t.Fatalf("request %T, want %T", in, want)
		}
		if check != nil {
			check(t, req)
		}
		return res, nil
	}
}

// fail returns a step that expects a request of type T and fails it.
func fail[T bin.Encoder](err error) step {
	return func(t *testing.T, in bin.Encoder) (bin.Encoder, error) {
		t.Helper()
		if _, ok := in.(T); !ok {
			var want T
			t.Fatalf("request %T, want %T", in, want)
		}
		return nil, err
	}
}

// testStorage returns a Storage whose account testAcct is served by the
// given steps, bypassing connection and login.
func testStorage(t *testing.T, bot bool, steps ...step) (*Storage, *scripted) {
	t.Helper()
	return testStorageWith(t, Config{}, bot, steps...)
}

// testStorageWith is testStorage with a configuration.
func testStorageWith(t *testing.T, cfg Config, bot bool, steps ...step) (*Storage, *scripted) {
	t.Helper()
	inv := &scripted{t: t, steps: steps}
	t.Cleanup(func() {
		if len(inv.steps) > 0 {
			t.Errorf("%d expected calls not made", len(inv.steps))
		}
	})
	return invokerStorage(t, cfg, bot, inv), inv
}

// invokerStorage returns a Storage whose account testAcct sends every call,
// file requests to any DC included, to inv.
func invokerStorage(t *testing.T, cfg Config, bot bool, inv tdtg.Invoker) *Storage {
	t.Helper()
	cfg.AppID, cfg.AppHash = 1, "hash"
	s := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	a := newAccount(testAcct)
	a.api, a.bot = tdtg.NewClient(inv), bot
	a.files = func(ctx context.Context, dc int) (tdtg.Invoker, error) { return inv, nil }
	close(a.ready)
	s.mu.Lock()
	s.accounts[testAcct] = a
	s.mu.Unlock()
	return s
}

// recordFileDCs records the DCs whose file invoker testAcct asks for.
func recordFileDCs(s *Storage) func() []int {
	var (
		mu  sync.Mutex
		dcs []int
	)
	s.mu.Lock()
	a := s.accounts[testAcct]
	s.mu.Unlock()
	files := a.files
	a.files = func(ctx context.Context, dc int) (tdtg.Invoker, error) {
		mu.Lock()
		dcs = append(dcs, dc)
		mu.Unlock()
		return files(ctx, dc)
	}
	return func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), dcs...)
	}
}

func channelMsg(id int, channel int64, text string, date int) *tdtg.Message {
	return &tdtg.Message{ID: id, PeerID: &tdtg.PeerChannel{ChannelID: channel}, Message: text, Date: date}
}

func TestSelf(t *testing.T) {
	s, _ := testStorage(t, true, expect(func(t *testing.T, req *tdtg.UsersGetUsersRequest) {
		if len(req.ID) != 1 || !reflect.DeepEqual(req.ID[0], &tdtg.InputUserSelf{}) {
			t.Errorf("users.getUsers ids = %v, want [inputUserSelf]", req.ID)
		}
	}, &tdtg.UserClassVector{Elems: []tdtg.UserClass{&tdtg.User{ID: 9, Username: "drive_bot", Bot: true}}}))
	got, err := s.Self(context.Background(), testAcct)
	if err != nil {
		t.Fatal(err)
	}
	if want := (tg.SelfInfo{ID: 9, Username: "drive_bot", Bot: true}); got != want {
		t.Fatalf("Self = %+v, want %+v", got, want)
	}
}

func TestBotResolvesChannelWithZeroHashAndSendsSilently(t *testing.T) {
	var randomID int64
	send := func(t *testing.T, in bin.Encoder) (bin.Encoder, error) {
		req, ok := in.(*tdtg.MessagesSendMessageRequest)
		if !ok {
			t.Fatalf("request %T, want messages.sendMessage", in)
		}
		if !req.Silent || req.Message != "hello" || req.RandomID == 0 {
			t.Errorf("sendMessage = silent %v, text %q, random id %d; want silent, hello, random id set", req.Silent, req.Message, req.RandomID)
		}
		if !reflect.DeepEqual(req.Peer, &tdtg.InputPeerChannel{ChannelID: 777, AccessHash: 1234}) {
			t.Errorf("peer = %v, want channel 777 with the resolved hash", req.Peer)
		}
		randomID = req.RandomID
		return &tdtg.Updates{Updates: []tdtg.UpdateClass{
			&tdtg.UpdateMessageID{ID: 42, RandomID: randomID},
			&tdtg.UpdateNewChannelMessage{Message: channelMsg(42, 777, "hello", 1_700_000_000)},
		}}, nil
	}
	s, _ := testStorage(t, true,
		expect(func(t *testing.T, req *tdtg.ChannelsGetChannelsRequest) {
			if len(req.ID) != 1 || !reflect.DeepEqual(req.ID[0], &tdtg.InputChannel{ChannelID: 777}) {
				t.Errorf("channels.getChannels ids = %v, want [channel 777 with access hash 0]", req.ID)
			}
		}, &tdtg.MessagesChats{Chats: []tdtg.ChatClass{&tdtg.Channel{ID: 777, AccessHash: 1234, Broadcast: true, Photo: &tdtg.ChatPhotoEmpty{}}}}),
		send, send, // the second send reuses the cached hash
	)
	ctx := context.Background()
	for range 2 {
		m, err := s.SendText(ctx, testAcct, tg.Peer{ChannelID: 777}, "hello")
		if err != nil {
			t.Fatal(err)
		}
		want := tg.Message{Ref: tg.MessageRef{Channel: 777, MessageID: 42}, Text: "hello", Date: time.Unix(1_700_000_000, 0)}
		if !m.Date.Equal(want.Date) || m.Ref != want.Ref || m.Text != want.Text || m.HasDocument {
			t.Fatalf("SendText = %+v, want %+v", m, want)
		}
	}
}

func TestBotChannelRejected(t *testing.T) {
	s, _ := testStorage(t, true, fail[*tdtg.ChannelsGetChannelsRequest](tgerr.New(400, "CHANNEL_INVALID")))
	_, err := s.SendText(context.Background(), testAcct, tg.Peer{ChannelID: 777}, "x")
	if !errors.Is(err, tg.ErrForbidden) {
		t.Fatalf("SendText to a channel the bot cannot resolve: %v, want ErrForbidden", err)
	}
}

func TestBotLearnsHashFromUpdates(t *testing.T) {
	s, _ := testStorage(t, true,
		expect(func(t *testing.T, req *tdtg.MessagesUpdatePinnedMessageRequest) {
			if !reflect.DeepEqual(req.Peer, &tdtg.InputPeerChannel{ChannelID: 777, AccessHash: 55}) {
				t.Errorf("peer = %v, want the hash learned from updates", req.Peer)
			}
		}, &tdtg.Updates{}))
	s.handleUpdates(testAcct, &tdtg.Updates{Chats: []tdtg.ChatClass{&tdtg.Channel{ID: 777, AccessHash: 55, Photo: &tdtg.ChatPhotoEmpty{}}}})
	if err := s.Pin(context.Background(), testAcct, tg.MessageRef{Channel: 777, MessageID: 3}); err != nil {
		t.Fatal(err)
	}
}

func TestUserResolvesChannelThroughDialogs(t *testing.T) {
	s, _ := testStorage(t, false,
		expect(func(t *testing.T, req *tdtg.MessagesGetDialogsRequest) {
			if req.Limit != dialogsPage || !reflect.DeepEqual(req.OffsetPeer, &tdtg.InputPeerEmpty{}) {
				t.Errorf("first getDialogs = %+v, want limit %d from the start", req, dialogsPage)
			}
		}, &tdtg.MessagesDialogsSlice{
			Count:    2,
			Dialogs:  []tdtg.DialogClass{&tdtg.Dialog{Peer: &tdtg.PeerChannel{ChannelID: 5}, TopMessage: 10}},
			Messages: []tdtg.MessageClass{channelMsg(10, 5, "x", 100)},
			Chats:    []tdtg.ChatClass{&tdtg.Channel{ID: 5, AccessHash: 50, Photo: &tdtg.ChatPhotoEmpty{}}},
		}),
		expect(func(t *testing.T, req *tdtg.MessagesGetDialogsRequest) {
			if req.OffsetID != 10 || req.OffsetDate != 100 || !reflect.DeepEqual(req.OffsetPeer, &tdtg.InputPeerChannel{ChannelID: 5, AccessHash: 50}) {
				t.Errorf("second getDialogs offsets = id %d, date %d, peer %v; want 10, 100, channel 5", req.OffsetID, req.OffsetDate, req.OffsetPeer)
			}
		}, &tdtg.MessagesDialogsSlice{
			Count:   2,
			Dialogs: []tdtg.DialogClass{&tdtg.Dialog{Peer: &tdtg.PeerChannel{ChannelID: 777}, TopMessage: 3}},
			Chats:   []tdtg.ChatClass{&tdtg.Channel{ID: 777, AccessHash: 99, Photo: &tdtg.ChatPhotoEmpty{}}},
		}),
		expect(func(t *testing.T, req *tdtg.ChannelsGetChannelsRequest) {
			if len(req.ID) != 1 || !reflect.DeepEqual(req.ID[0], &tdtg.InputChannel{ChannelID: 777, AccessHash: 99}) {
				t.Errorf("getChannels ids = %v, want channel 777 with hash 99", req.ID)
			}
		}, &tdtg.MessagesChats{Chats: []tdtg.ChatClass{&tdtg.Channel{ID: 777, AccessHash: 99, Photo: &tdtg.ChatPhotoEmpty{}}}}),
		expect(func(t *testing.T, req *tdtg.ChannelsDeleteMessagesRequest) {
			if !reflect.DeepEqual(req.Channel, &tdtg.InputChannel{ChannelID: 777, AccessHash: 99}) || !reflect.DeepEqual(req.ID, []int{1, 2}) {
				t.Errorf("deleteMessages = %+v", req)
			}
		}, &tdtg.MessagesAffectedMessages{}),
		// Channel 5 was learned from the dialogs: no further resolution.
		expect[*tdtg.ChannelsDeleteMessagesRequest](nil, &tdtg.MessagesAffectedMessages{}),
	)
	ctx := context.Background()
	if err := s.DeleteMessages(ctx, testAcct, 777, []int{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessages(ctx, testAcct, 5, []int{1}); err != nil {
		t.Fatal(err)
	}
}

func TestUserChannelNotInDialogs(t *testing.T) {
	s, _ := testStorage(t, false, expect[*tdtg.MessagesGetDialogsRequest](nil, &tdtg.MessagesDialogs{}))
	if _, err := s.GetMessages(context.Background(), testAcct, 777, []int{1}); !errors.Is(err, tg.ErrForbidden) {
		t.Fatalf("GetMessages in a channel missing from the dialogs: %v, want ErrForbidden", err)
	}
}

func TestGetMessagesOrderAndConversion(t *testing.T) {
	doc := &tdtg.MessageMediaDocument{Document: &tdtg.Document{ID: 1, Size: 1000, Attributes: []tdtg.DocumentAttributeClass{
		&tdtg.DocumentAttributeFilename{FileName: "a.bin"},
	}}}
	docMsg := channelMsg(4, 777, "cap", 200)
	docMsg.Media = doc
	s, _ := testStorage(t, true,
		expect(func(t *testing.T, req *tdtg.ChannelsGetMessagesRequest) {
			want := []tdtg.InputMessageClass{&tdtg.InputMessageID{ID: 3}, &tdtg.InputMessageID{ID: 9}, &tdtg.InputMessageID{ID: 4}}
			if !reflect.DeepEqual(req.ID, want) || !reflect.DeepEqual(req.Channel, &tdtg.InputChannel{ChannelID: 777, AccessHash: 1}) {
				t.Errorf("getMessages = %+v", req)
			}
		}, &tdtg.MessagesChannelMessages{Messages: []tdtg.MessageClass{
			docMsg, &tdtg.MessageEmpty{ID: 9}, channelMsg(3, 777, "text", 100),
		}}),
	)
	s.peers.set(testAcct, 777, 1)
	ctx := context.Background()
	got, err := s.GetMessages(ctx, testAcct, 777, []int{3, 9, 4})
	if err != nil {
		t.Fatal(err)
	}
	want := []tg.Message{
		{Ref: tg.MessageRef{Channel: 777, MessageID: 3}, Text: "text", Date: time.Unix(100, 0)},
		{Ref: tg.MessageRef{Channel: 777, MessageID: 4}, FileName: "a.bin", Size: 1000, Caption: "cap", Text: "cap", HasDocument: true, Date: time.Unix(200, 0)},
	}
	if len(got) != len(want) {
		t.Fatalf("GetMessages = %+v, want %+v", got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if !g.Date.Equal(w.Date) {
			t.Errorf("message %d date %v, want %v", i, g.Date, w.Date)
		}
		g.Date, w.Date = time.Time{}, time.Time{}
		if g != w {
			t.Errorf("message %d = %+v, want %+v", i, g, w)
		}
	}
	if got, err := s.GetMessages(ctx, testAcct, 777, nil); err != nil || len(got) != 0 {
		t.Fatalf("GetMessages() = %v, %v; want none without a call", got, err)
	}
}

func TestEditTextAndPin(t *testing.T) {
	ref := tg.MessageRef{Channel: 777, MessageID: 42}
	s, _ := testStorage(t, true,
		expect(func(t *testing.T, req *tdtg.MessagesEditMessageRequest) {
			if req.ID != 42 || req.Message != "v2" {
				t.Errorf("editMessage = %+v", req)
			}
		}, &tdtg.Updates{}),
		fail[*tdtg.MessagesEditMessageRequest](tgerr.New(400, "MESSAGE_NOT_MODIFIED")),
		fail[*tdtg.MessagesEditMessageRequest](tgerr.New(400, "MESSAGE_ID_INVALID")),
		expect(func(t *testing.T, req *tdtg.MessagesUpdatePinnedMessageRequest) {
			if !req.Silent || req.Unpin || req.ID != 42 {
				t.Errorf("updatePinnedMessage = %+v, want a silent pin of 42", req)
			}
		}, &tdtg.Updates{}),
		fail[*tdtg.MessagesUpdatePinnedMessageRequest](tgerr.New(400, "MESSAGE_ID_INVALID")),
	)
	s.peers.set(testAcct, 777, 1)
	ctx := context.Background()
	if err := s.EditText(ctx, testAcct, ref, "v2"); err != nil {
		t.Fatalf("EditText: %v", err)
	}
	if err := s.EditText(ctx, testAcct, ref, "v2"); err != nil {
		t.Fatalf("EditText to the same text: %v", err)
	}
	if err := s.EditText(ctx, testAcct, ref, "x"); !errors.Is(err, tg.ErrNotFound) {
		t.Fatalf("EditText of a missing message: %v, want ErrNotFound", err)
	}
	if err := s.EditText(ctx, testAcct, ref, ""); err == nil {
		t.Fatal("EditText with empty text succeeded")
	}
	if _, err := s.SendText(ctx, testAcct, tg.Peer{ChannelID: 777}, ""); err == nil {
		t.Fatal("SendText with empty text succeeded")
	}
	if err := s.Pin(ctx, testAcct, ref); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	if err := s.Pin(ctx, testAcct, ref); !errors.Is(err, tg.ErrNotFound) {
		t.Fatalf("Pin of a missing message: %v, want ErrNotFound", err)
	}
}

func TestDeleteMessagesLimits(t *testing.T) {
	s, _ := testStorage(t, true)
	s.peers.set(testAcct, 777, 1)
	ctx := context.Background()
	if err := s.DeleteMessages(ctx, testAcct, 777, make([]int, tg.MaxDeleteIDs+1)); !errors.Is(err, tg.ErrTooManyIDs) {
		t.Fatalf("DeleteMessages with %d ids: %v, want ErrTooManyIDs", tg.MaxDeleteIDs+1, err)
	}
	if err := s.DeleteMessages(ctx, testAcct, 777, nil); err != nil {
		t.Fatalf("DeleteMessages(): %v", err)
	}
}

func TestCreateChannel(t *testing.T) {
	s, _ := testStorage(t, false,
		expect(func(t *testing.T, req *tdtg.ChannelsCreateChannelRequest) {
			if !req.Broadcast || req.Megagroup || req.Title != "Drive" || req.About != "files" {
				t.Errorf("createChannel = %+v, want a broadcast channel Drive/files", req)
			}
		}, &tdtg.Updates{Chats: []tdtg.ChatClass{&tdtg.Channel{ID: 900, AccessHash: 91, Broadcast: true, Title: "Drive", Photo: &tdtg.ChatPhotoEmpty{}}}}),
		// The new channel's hash is cached: no resolution before the send.
		expect(func(t *testing.T, req *tdtg.MessagesSendMessageRequest) {
			if !reflect.DeepEqual(req.Peer, &tdtg.InputPeerChannel{ChannelID: 900, AccessHash: 91}) {
				t.Errorf("peer = %v, want the created channel", req.Peer)
			}
		}, &tdtg.Updates{Updates: []tdtg.UpdateClass{&tdtg.UpdateNewChannelMessage{Message: channelMsg(1, 900, "hi", 5)}}}),
	)
	ctx := context.Background()
	p, err := s.CreateChannel(ctx, testAcct, "Drive", "files")
	if err != nil {
		t.Fatal(err)
	}
	if p != (tg.Peer{ChannelID: 900}) {
		t.Fatalf("CreateChannel = %+v, want channel 900", p)
	}
	if _, err := s.SendText(ctx, testAcct, p, "hi"); err != nil {
		t.Fatal(err)
	}
}

func TestBotCannotCreateChannel(t *testing.T) {
	s, _ := testStorage(t, true)
	if _, err := s.CreateChannel(context.Background(), testAcct, "Drive", ""); !errors.Is(err, tg.ErrForbidden) {
		t.Fatalf("CreateChannel by a bot: %v, want ErrForbidden", err)
	}
}

func TestAddAdmin(t *testing.T) {
	s, _ := testStorage(t, false,
		expect(func(t *testing.T, req *tdtg.ContactsResolveUsernameRequest) {
			if req.Username != "drive_bot" {
				t.Errorf("resolveUsername %q, want drive_bot", req.Username)
			}
		}, &tdtg.ContactsResolvedPeer{
			Peer:  &tdtg.PeerUser{UserID: 55},
			Users: []tdtg.UserClass{&tdtg.User{ID: 55, AccessHash: 66, Bot: true}},
		}),
		expect(func(t *testing.T, req *tdtg.ChannelsEditAdminRequest) {
			if !reflect.DeepEqual(req.Channel, &tdtg.InputChannel{ChannelID: 777, AccessHash: 1}) ||
				!reflect.DeepEqual(req.UserID, &tdtg.InputUser{UserID: 55, AccessHash: 66}) {
				t.Errorf("editAdmin channel/user = %v / %v", req.Channel, req.UserID)
			}
			r := req.AdminRights
			if !r.PostMessages || !r.EditMessages || !r.DeleteMessages || !r.PinMessages || r.AddAdmins {
				t.Errorf("admin rights = %+v, want post, edit, delete and pin only", r)
			}
		}, &tdtg.Updates{}),
	)
	s.peers.set(testAcct, 777, 1)
	if err := s.AddAdmin(context.Background(), testAcct, tg.Peer{ChannelID: 777}, "@drive_bot"); err != nil {
		t.Fatal(err)
	}
}

func TestRevokedAccountStaysStopped(t *testing.T) {
	s, _ := testStorage(t, false, fail[*tdtg.UsersGetUsersRequest](tgerr.New(401, "AUTH_KEY_UNREGISTERED")))
	ctx := context.Background()
	if _, err := s.Self(ctx, testAcct); !errors.Is(err, tg.ErrAuthRevoked) {
		t.Fatalf("Self with a revoked key: %v, want ErrAuthRevoked", err)
	}
	// No further call is made: the scripted invoker would fail it.
	if _, err := s.Self(ctx, testAcct); !errors.Is(err, tg.ErrAuthRevoked) {
		t.Fatalf("Self after revocation: %v, want ErrAuthRevoked", err)
	}
}

func TestCanceledContextMakesNoCall(t *testing.T) {
	s, _ := testStorage(t, true)
	s.peers.set(testAcct, 777, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.SendText(ctx, testAcct, tg.Peer{ChannelID: 777}, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SendText: %v, want context.Canceled", err)
	}
}

func TestSendTextDuplicateIsOutcomeUnknown(t *testing.T) {
	s, _ := testStorage(t, true, fail[*tdtg.MessagesSendMessageRequest](tgerr.New(500, "RANDOM_ID_DUPLICATE")))
	s.peers.set(testAcct, 777, 1)
	_, err := s.SendText(context.Background(), testAcct, tg.Peer{ChannelID: 777}, "x")
	if !errors.Is(err, tg.ErrOutcomeUnknown) || !tgerr.Is(err, "RANDOM_ID_DUPLICATE") {
		t.Fatalf("SendText answered RANDOM_ID_DUPLICATE: %v, want ErrOutcomeUnknown keeping the RPC error", err)
	}
}
