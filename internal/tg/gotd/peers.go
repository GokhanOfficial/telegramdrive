package gotd

import (
	"context"
	"fmt"
	"sync"

	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// dialogsPage is the page size of messages.getDialogs.
const dialogsPage = 100

type peerKey struct {
	acct    tg.AccountID
	channel int64
}

// peerCache holds channel access hashes per account: access hashes are
// valid only for the account that received them.
type peerCache struct {
	mu     sync.Mutex
	hashes map[peerKey]int64
}

func (c *peerCache) get(acct tg.AccountID, channel int64) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.hashes[peerKey{acct, channel}]
	return h, ok
}

func (c *peerCache) set(acct tg.AccountID, channel, hash int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hashes[peerKey{acct, channel}] = hash
}

func (c *peerCache) delete(acct tg.AccountID, channel int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.hashes, peerKey{acct, channel})
}

// forget drops all hashes of an account.
func (c *peerCache) forget(acct tg.AccountID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.hashes {
		if k.acct == acct {
			delete(c.hashes, k)
		}
	}
}

// learnChats caches the access hashes of the channels in chats. Min
// channels carry a hash that is not valid for the account and are skipped.
func (c *peerCache) learnChats(acct tg.AccountID, chats []tdtg.ChatClass) {
	for _, ch := range chats {
		if ch, ok := ch.(*tdtg.Channel); ok && !ch.Min {
			c.set(acct, ch.ID, ch.AccessHash)
		}
	}
}

// learnUpdates caches the channels carried by an updates result.
func (c *peerCache) learnUpdates(acct tg.AccountID, u tdtg.UpdatesClass) {
	switch u := u.(type) {
	case *tdtg.Updates:
		c.learnChats(acct, u.Chats)
	case *tdtg.UpdatesCombined:
		c.learnChats(acct, u.Chats)
	}
}

// handleUpdates is the update handler of bot clients.
func (s *Storage) handleUpdates(acct tg.AccountID, u tdtg.UpdatesClass) {
	s.peers.learnUpdates(acct, u)
	s.captureInbox(acct, u)
}

// inputChannel returns the channel as the account may address it.
//
// Bots ask channels.getChannels with access hash 0, which Telegram accepts
// for channels the bot is a member of, and fall back to hashes learned from
// updates. Users look the channel up in their dialogs, then confirm it with
// channels.getChannels.
func (s *Storage) inputChannel(ctx context.Context, a *account, channel int64) (*tdtg.InputChannel, error) {
	if h, ok := s.peers.get(a.id, channel); ok {
		return &tdtg.InputChannel{ChannelID: channel, AccessHash: h}, nil
	}
	select {
	case a.resolving <- struct{}{}:
		defer func() { <-a.resolving }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if h, ok := s.peers.get(a.id, channel); ok {
		return &tdtg.InputChannel{ChannelID: channel, AccessHash: h}, nil
	}
	var hash int64
	if !a.bot {
		h, err := s.hashFromDialogs(ctx, a, channel)
		if err != nil {
			return nil, err
		}
		hash = h
	}
	in := &tdtg.InputChannel{ChannelID: channel, AccessHash: hash}
	res, err := a.api.ChannelsGetChannels(ctx, []tdtg.InputChannelClass{in})
	if err != nil {
		if tgerr.Is(err, "CHANNEL_INVALID") {
			return nil, fmt.Errorf("%w: account %d cannot resolve channel %d: %w", tg.ErrForbidden, a.id, channel, err)
		}
		return nil, err
	}
	for _, ch := range res.GetChats() {
		switch ch := ch.(type) {
		case *tdtg.Channel:
			if ch.ID == channel {
				s.peers.learnChats(a.id, []tdtg.ChatClass{ch})
				return &tdtg.InputChannel{ChannelID: channel, AccessHash: ch.AccessHash}, nil
			}
		case *tdtg.ChannelForbidden:
			if ch.ID == channel {
				return nil, fmt.Errorf("%w: account %d is banned from channel %d", tg.ErrForbidden, a.id, channel)
			}
		}
	}
	return nil, fmt.Errorf("%w: channel %d not returned for account %d", tg.ErrForbidden, channel, a.id)
}

// inputPeer is inputChannel as an InputPeer.
func (s *Storage) inputPeer(ctx context.Context, a *account, channel int64) (*tdtg.InputPeerChannel, error) {
	in, err := s.inputChannel(ctx, a, channel)
	if err != nil {
		return nil, err
	}
	return &tdtg.InputPeerChannel{ChannelID: in.ChannelID, AccessHash: in.AccessHash}, nil
}

// hashFromDialogs pages through the user's dialogs, caching every channel
// hash seen, until it finds channel.
func (s *Storage) hashFromDialogs(ctx context.Context, a *account, channel int64) (int64, error) {
	req := &tdtg.MessagesGetDialogsRequest{OffsetPeer: &tdtg.InputPeerEmpty{}, Limit: dialogsPage}
	seen := 0
	for {
		res, err := a.api.MessagesGetDialogs(ctx, req)
		if err != nil {
			return 0, err
		}
		var (
			dialogs  []tdtg.DialogClass
			messages []tdtg.MessageClass
			chats    []tdtg.ChatClass
			users    []tdtg.UserClass
			count    int
			last     bool
		)
		switch r := res.(type) {
		case *tdtg.MessagesDialogs:
			dialogs, messages, chats, users, last = r.Dialogs, r.Messages, r.Chats, r.Users, true
		case *tdtg.MessagesDialogsSlice:
			dialogs, messages, chats, users, count = r.Dialogs, r.Messages, r.Chats, r.Users, r.Count
		default: // messages.dialogsNotModified: not requested (hash 0)
			last = true
		}
		s.peers.learnChats(a.id, chats)
		if h, ok := s.peers.get(a.id, channel); ok {
			return h, nil
		}
		seen += len(dialogs)
		if last || len(dialogs) == 0 || seen >= count {
			return 0, fmt.Errorf("%w: channel %d is not among the dialogs of account %d", tg.ErrForbidden, channel, a.id)
		}
		next, ok := s.dialogsOffset(a.id, dialogs[len(dialogs)-1], messages, users)
		if !ok {
			return 0, fmt.Errorf("%w: channel %d not found (dialogs not pageable) for account %d", tg.ErrForbidden, channel, a.id)
		}
		next.Limit = dialogsPage
		req = next
	}
}

// dialogsOffset returns the request for the page after dialog d.
func (s *Storage) dialogsOffset(acct tg.AccountID, d tdtg.DialogClass, messages []tdtg.MessageClass, users []tdtg.UserClass) (*tdtg.MessagesGetDialogsRequest, bool) {
	dlg, ok := d.(*tdtg.Dialog)
	if !ok {
		return nil, false
	}
	var peer tdtg.InputPeerClass
	switch p := dlg.Peer.(type) {
	case *tdtg.PeerChannel:
		h, ok := s.peers.get(acct, p.ChannelID)
		if !ok {
			return nil, false
		}
		peer = &tdtg.InputPeerChannel{ChannelID: p.ChannelID, AccessHash: h}
	case *tdtg.PeerChat:
		peer = &tdtg.InputPeerChat{ChatID: p.ChatID}
	case *tdtg.PeerUser:
		for _, u := range users {
			if u, ok := u.(*tdtg.User); ok && u.ID == p.UserID {
				peer = &tdtg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash}
			}
		}
		if peer == nil {
			return nil, false
		}
	default:
		return nil, false
	}
	req := &tdtg.MessagesGetDialogsRequest{OffsetPeer: peer, OffsetID: dlg.TopMessage}
	for _, m := range messages {
		if m.GetID() == dlg.TopMessage && samePeer(peerOf(m), dlg.Peer) {
			if msg, ok := m.(interface{ GetDate() int }); ok {
				req.OffsetDate = msg.GetDate()
			}
			break
		}
	}
	return req, true
}

func peerOf(m tdtg.MessageClass) tdtg.PeerClass {
	switch m := m.(type) {
	case *tdtg.Message:
		return m.PeerID
	case *tdtg.MessageService:
		return m.PeerID
	}
	return nil
}

func samePeer(a, b tdtg.PeerClass) bool {
	switch a := a.(type) {
	case *tdtg.PeerChannel:
		b, ok := b.(*tdtg.PeerChannel)
		return ok && a.ChannelID == b.ChannelID
	case *tdtg.PeerChat:
		b, ok := b.(*tdtg.PeerChat)
		return ok && a.ChatID == b.ChatID
	case *tdtg.PeerUser:
		b, ok := b.(*tdtg.PeerUser)
		return ok && a.UserID == b.UserID
	}
	return false
}

// ChannelAdmin verifies the permissions required for storing documents.
func (s *Storage) ChannelAdmin(ctx context.Context, acct tg.AccountID, channel int64) (title string, hash int64, err error) {
	err = s.do(ctx, acct, func(a *account) error {
		in, err := s.inputChannel(ctx, a, channel)
		if err != nil {
			return err
		}
		result, err := a.api.ChannelsGetChannels(ctx, []tdtg.InputChannelClass{in})
		if err != nil {
			if tgerr.Is(err, "CHANNEL_INVALID") {
				s.peers.delete(a.id, channel)
				return fmt.Errorf("%w: account %d cannot resolve channel %d: %w", tg.ErrForbidden, a.id, channel, err)
			}
			return err
		}
		for _, chat := range result.GetChats() {
			c, ok := chat.(*tdtg.Channel)
			if !ok || c.ID != channel || !c.Broadcast {
				continue
			}
			if !c.Creator && !(c.AdminRights.PostMessages && c.AdminRights.EditMessages && c.AdminRights.DeleteMessages) {
				return tg.ErrForbidden
			}
			title, hash = c.Title, in.AccessHash
			return nil
		}
		s.peers.delete(a.id, channel)
		return tg.ErrForbidden
	})
	return
}
