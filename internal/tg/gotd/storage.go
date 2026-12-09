package gotd

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

var _ tg.Storage = (*Storage)(nil)

// errNoText: Telegram rejects empty messages (MESSAGE_EMPTY).
var errNoText = errors.New("tg/gotd: empty message text")

// getMessagesBatch is the most ids asked per channels.getMessages call.
const getMessagesBatch = 100

// Self implements tg.Storage.
func (s *Storage) Self(ctx context.Context, acct tg.AccountID) (tg.SelfInfo, error) {
	var info tg.SelfInfo
	err := s.do(ctx, acct, func(a *account) error {
		users, err := a.api.UsersGetUsers(ctx, []tdtg.InputUserClass{&tdtg.InputUserSelf{}})
		if err != nil {
			return err
		}
		if len(users) != 1 {
			return fmt.Errorf("tg/gotd: users.getUsers(self) returned %d users", len(users))
		}
		u, ok := users[0].(*tdtg.User)
		if !ok {
			return fmt.Errorf("tg/gotd: users.getUsers(self) returned %T", users[0])
		}
		info = tg.SelfInfo{ID: u.ID, Username: u.Username, Bot: u.Bot, Premium: u.Premium}
		return nil
	})
	return info, err
}

// SendText implements tg.Storage. The message is sent silently. A transport
// failure, a 500/-503 answer or context cancellation during the send is
// tg.ErrOutcomeUnknown (see sendErr).
func (s *Storage) SendText(ctx context.Context, acct tg.AccountID, peer tg.Peer, text string) (tg.Message, error) {
	if text == "" {
		return tg.Message{}, errNoText
	}
	var out tg.Message
	err := s.do(ctx, acct, func(a *account) error {
		p, err := s.inputPeer(ctx, a, peer.ChannelID)
		if err != nil {
			return err
		}
		randomID, err := randomInt64()
		if err != nil {
			return err
		}
		res, err := a.api.MessagesSendMessage(ctx, &tdtg.MessagesSendMessageRequest{
			Peer:      p,
			Message:   text,
			RandomID:  randomID,
			Silent:    true,
			NoWebpage: true,
		})
		if err != nil {
			return s.channelErr(a, peer.ChannelID, sendErr(err))
		}
		s.peers.learnUpdates(a.id, res)
		m, err := sentMessage(res, peer.ChannelID, randomID)
		if err != nil {
			return err
		}
		out, _ = toMessage(peer.ChannelID, m)
		return nil
	})
	return out, err
}

// EditText implements tg.Storage.
func (s *Storage) EditText(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, text string) error {
	if text == "" {
		return errNoText
	}
	return s.do(ctx, acct, func(a *account) error {
		p, err := s.inputPeer(ctx, a, ref.Channel)
		if err != nil {
			return err
		}
		_, err = a.api.MessagesEditMessage(ctx, &tdtg.MessagesEditMessageRequest{
			Peer:      p,
			ID:        ref.MessageID,
			Message:   text,
			NoWebpage: true,
		})
		return s.channelErr(a, ref.Channel, err)
	})
}

// Pin implements tg.Storage: a silent pin.
func (s *Storage) Pin(ctx context.Context, acct tg.AccountID, ref tg.MessageRef) error {
	return s.do(ctx, acct, func(a *account) error {
		p, err := s.inputPeer(ctx, a, ref.Channel)
		if err != nil {
			return err
		}
		_, err = a.api.MessagesUpdatePinnedMessage(ctx, &tdtg.MessagesUpdatePinnedMessageRequest{
			Peer:   p,
			ID:     ref.MessageID,
			Silent: true,
		})
		return s.channelErr(a, ref.Channel, err)
	})
}

// GetMessages implements tg.Storage.
func (s *Storage) GetMessages(ctx context.Context, acct tg.AccountID, channel int64, ids []int) ([]tg.Message, error) {
	if len(ids) == 0 {
		return nil, ctx.Err()
	}
	found := make(map[int]tg.Message, len(ids))
	err := s.do(ctx, acct, func(a *account) error {
		in, err := s.inputChannel(ctx, a, channel)
		if err != nil {
			return err
		}
		for start := 0; start < len(ids); start += getMessagesBatch {
			batch := ids[start:min(len(ids), start+getMessagesBatch)]
			req := &tdtg.ChannelsGetMessagesRequest{Channel: in}
			for _, id := range batch {
				req.ID = append(req.ID, &tdtg.InputMessageID{ID: id})
			}
			res, err := a.api.ChannelsGetMessages(ctx, req)
			if err != nil {
				return s.channelErr(a, channel, err)
			}
			msgs, ok := res.AsModified()
			if !ok {
				return fmt.Errorf("tg/gotd: channels.getMessages returned %T", res)
			}
			for _, m := range msgs.GetMessages() {
				if msg, ok := toMessage(channel, m); ok {
					found[msg.Ref.MessageID] = msg
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]tg.Message, 0, len(found))
	for _, id := range ids {
		if m, ok := found[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// DeleteMessages implements tg.Storage.
func (s *Storage) DeleteMessages(ctx context.Context, acct tg.AccountID, channel int64, ids []int) error {
	if len(ids) > tg.MaxDeleteIDs {
		return fmt.Errorf("%w: %d ids", tg.ErrTooManyIDs, len(ids))
	}
	if len(ids) == 0 {
		return ctx.Err()
	}
	return s.do(ctx, acct, func(a *account) error {
		in, err := s.inputChannel(ctx, a, channel)
		if err != nil {
			return err
		}
		_, err = a.api.ChannelsDeleteMessages(ctx, &tdtg.ChannelsDeleteMessagesRequest{Channel: in, ID: ids})
		if err == nil {
			s.forgetDocuments(channel, ids)
		}
		return s.channelErr(a, channel, err)
	})
}

// CreateChannel implements tg.Storage.
func (s *Storage) CreateChannel(ctx context.Context, acct tg.AccountID, title, about string) (tg.Peer, error) {
	var peer tg.Peer
	err := s.do(ctx, acct, func(a *account) error {
		if a.bot {
			return fmt.Errorf("%w: account %d is a bot and cannot create channels", tg.ErrForbidden, acct)
		}
		res, err := a.api.ChannelsCreateChannel(ctx, &tdtg.ChannelsCreateChannelRequest{
			Broadcast: true,
			Title:     title,
			About:     about,
		})
		if err != nil {
			return sendErr(err)
		}
		s.peers.learnUpdates(a.id, res)
		for _, ch := range updatesChats(res) {
			if ch, ok := ch.(*tdtg.Channel); ok {
				peer = tg.Peer{ChannelID: ch.ID}
				return nil
			}
		}
		return fmt.Errorf("%w: tg/gotd: channels.createChannel returned no channel", tg.ErrOutcomeUnknown)
	})
	return peer, err
}

// AddAdmin implements tg.Storage: the user may post, edit, delete and pin
// messages.
func (s *Storage) AddAdmin(ctx context.Context, acct tg.AccountID, peer tg.Peer, username string) error {
	username = strings.TrimPrefix(username, "@")
	if username == "" {
		return errors.New("tg/gotd: empty username")
	}
	return s.do(ctx, acct, func(a *account) error {
		in, err := s.inputChannel(ctx, a, peer.ChannelID)
		if err != nil {
			return err
		}
		res, err := a.api.ContactsResolveUsername(ctx, &tdtg.ContactsResolveUsernameRequest{Username: username})
		if err != nil {
			if tgerr.Is(err, "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID") {
				return fmt.Errorf("%w: user @%s: %w", tg.ErrNotFound, username, err)
			}
			return err
		}
		pu, ok := res.Peer.(*tdtg.PeerUser)
		if !ok {
			return fmt.Errorf("%w: @%s is not a user", tg.ErrNotFound, username)
		}
		var user *tdtg.InputUser
		for _, u := range res.Users {
			if u, ok := u.(*tdtg.User); ok && u.ID == pu.UserID {
				user = &tdtg.InputUser{UserID: u.ID, AccessHash: u.AccessHash}
			}
		}
		if user == nil {
			return fmt.Errorf("tg/gotd: contacts.resolveUsername(@%s) returned no user", username)
		}
		_, err = a.api.ChannelsEditAdmin(ctx, &tdtg.ChannelsEditAdminRequest{
			Channel: in,
			UserID:  user,
			AdminRights: tdtg.ChatAdminRights{
				PostMessages:   true,
				EditMessages:   true,
				DeleteMessages: true,
				PinMessages:    true,
			},
		})
		return s.channelErr(a, peer.ChannelID, err)
	})
}

// channelErr adds the channel to err and forgets a cached access hash that
// Telegram no longer accepts.
func (s *Storage) channelErr(a *account, channel int64, err error) error {
	if err == nil {
		return nil
	}
	if tgerr.Is(err, "CHANNEL_INVALID", "CHANNEL_PRIVATE") {
		s.peers.delete(a.id, channel)
	}
	return fmt.Errorf("tg/gotd: channel %d: %w", channel, err)
}

func randomInt64() (int64, error) {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, err
		}
		if v := int64(binary.LittleEndian.Uint64(b[:])); v != 0 {
			return v, nil
		}
	}
}

// updatesList returns the updates of an updates result.
func updatesList(u tdtg.UpdatesClass) []tdtg.UpdateClass {
	switch u := u.(type) {
	case *tdtg.Updates:
		return u.Updates
	case *tdtg.UpdatesCombined:
		return u.Updates
	case *tdtg.UpdateShort:
		return []tdtg.UpdateClass{u.Update}
	}
	return nil
}

func updatesChats(u tdtg.UpdatesClass) []tdtg.ChatClass {
	switch u := u.(type) {
	case *tdtg.Updates:
		return u.Chats
	case *tdtg.UpdatesCombined:
		return u.Chats
	}
	return nil
}

// sentMessage finds the message a send created in channel: the one whose
// id Telegram reported for randomID, or else the only new message. Telegram
// accepted the send, so if no such message is found it may still have been
// posted: the error is tg.ErrOutcomeUnknown (a blind retry, with a new
// random id, could post it twice; callers reconcile by reading the channel).
func sentMessage(u tdtg.UpdatesClass, channel, randomID int64) (*tdtg.Message, error) {
	updates := updatesList(u)
	id := 0
	for _, up := range updates {
		if up, ok := up.(*tdtg.UpdateMessageID); ok && up.RandomID == randomID {
			id = up.ID
		}
	}
	var found []*tdtg.Message
	for _, up := range updates {
		var mc tdtg.MessageClass
		switch up := up.(type) {
		case *tdtg.UpdateNewChannelMessage:
			mc = up.Message
		case *tdtg.UpdateNewMessage:
			mc = up.Message
		default:
			continue
		}
		m, ok := mc.(*tdtg.Message)
		if !ok || !samePeer(m.PeerID, &tdtg.PeerChannel{ChannelID: channel}) {
			continue
		}
		if id != 0 && m.ID == id {
			return m, nil
		}
		found = append(found, m)
	}
	if id == 0 && len(found) == 1 {
		return found[0], nil
	}
	return nil, fmt.Errorf("%w: tg/gotd: sent message not found in %T (id %d, %d candidates)", tg.ErrOutcomeUnknown, u, id, len(found))
}

// toMessage converts a channel message; ok is false for empty messages
// (ids that do not exist). Service messages have neither text nor document.
func toMessage(channel int64, mc tdtg.MessageClass) (tg.Message, bool) {
	switch m := mc.(type) {
	case *tdtg.Message:
		out := tg.Message{
			Ref:  tg.MessageRef{Channel: channel, MessageID: m.ID},
			Text: m.Message,
			Date: time.Unix(int64(m.Date), 0),
		}
		if date, ok := m.GetEditDate(); ok {
			edited := time.Unix(int64(date), 0).UTC()
			out.EditedAt = &edited
		}
		if md, ok := m.Media.(*tdtg.MessageMediaDocument); ok {
			if doc, ok := md.Document.(*tdtg.Document); ok {
				out.HasDocument = true
				out.Size = doc.Size
				out.Caption = m.Message
				for _, attr := range doc.Attributes {
					if fn, ok := attr.(*tdtg.DocumentAttributeFilename); ok {
						out.FileName = fn.FileName
					}
				}
			}
		}
		return out, true
	case *tdtg.MessageService:
		return tg.Message{
			Ref:  tg.MessageRef{Channel: channel, MessageID: m.ID},
			Date: time.Unix(int64(m.Date), 0),
		}, true
	}
	return tg.Message{}, false
}

// SetChannelTitle makes a created channel discoverable by its permanent id.
func (s *Storage) SetChannelTitle(ctx context.Context, acct tg.AccountID, id int64, title string) error {
	return s.do(ctx, acct, func(a *account) error {
		channel, err := s.inputChannel(ctx, a, id)
		if err != nil {
			return err
		}
		_, err = a.api.ChannelsEditTitle(ctx, &tdtg.ChannelsEditTitleRequest{Channel: channel, Title: title})
		return err
	})
}
