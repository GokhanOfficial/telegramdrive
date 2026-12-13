package gotd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/gotd/td/telegram/downloader"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

var _ tg.ImportStorage = (*Storage)(nil)

// Use Telegram's signed dialog IDs so the kind survives queueing without
// a peer cache. Access hashes are scoped to the source account.
const channelBase int64 = 1_000_000_000_000

func dialogID(p tdtg.PeerClass) int64 {
	switch p := p.(type) {
	case *tdtg.PeerChannel:
		return -channelBase - p.ChannelID
	case *tdtg.PeerChat:
		return -p.ChatID
	case *tdtg.PeerUser:
		return p.UserID
	}
	return 0
}

func importPeer(id, hash int64) tdtg.InputPeerClass {
	switch {
	case id < -channelBase:
		return &tdtg.InputPeerChannel{ChannelID: -channelBase - id, AccessHash: hash}
	case id < 0:
		return &tdtg.InputPeerChat{ChatID: -id}
	default:
		return &tdtg.InputPeerUser{UserID: id, AccessHash: hash}
	}
}

func (s *Storage) ListDialogs(ctx context.Context, acct tg.AccountID, limit int) ([]tg.ImportDialog, error) {
	var out []tg.ImportDialog
	err := s.do(ctx, acct, func(a *account) error {
		if a.bot {
			return tg.ErrForbidden
		}
		result, err := a.api.MessagesGetDialogs(ctx, &tdtg.MessagesGetDialogsRequest{OffsetPeer: &tdtg.InputPeerEmpty{}, Limit: limit})
		if err != nil {
			return err
		}
		page, ok := result.AsModified()
		if !ok {
			return nil
		}
		s.peers.learnChats(acct, page.GetChats())
		byID := map[int64]tg.ImportDialog{}
		for _, user := range page.GetUsers() {
			if u, ok := user.(*tdtg.User); ok && !u.Deleted {
				d := tg.ImportDialog{ChatID: u.ID, AccessHash: u.AccessHash, Kind: "user", Title: strings.TrimSpace(u.FirstName + " " + u.LastName), Username: u.Username}
				if u.Self {
					d.Kind, d.Title = "saved", "Saved Messages"
				}
				byID[d.ChatID] = d
			}
		}
		for _, chat := range page.GetChats() {
			var d tg.ImportDialog
			switch c := chat.(type) {
			case *tdtg.Chat:
				d = tg.ImportDialog{ChatID: -c.ID, Kind: "group", Title: c.Title}
			case *tdtg.Channel:
				d = tg.ImportDialog{ChatID: -channelBase - c.ID, AccessHash: c.AccessHash, Kind: "channel", Title: c.Title, Username: c.Username}
				if c.Megagroup {
					d.Kind = "group"
				}
			default:
				continue
			}
			byID[d.ChatID] = d
		}
		for _, entry := range page.GetDialogs() {
			if d, ok := entry.(*tdtg.Dialog); ok {
				if info, ok := byID[dialogID(d.Peer)]; ok {
					out = append(out, info)
				}
			}
		}
		return nil
	})
	return out, err
}

type sourceMedia struct {
	file     tg.ImportFile
	dc       int
	location tdtg.InputFileLocationClass
}

func mediaForImport(m *tdtg.Message, hash int64) (sourceMedia, bool) {
	var src sourceMedia
	if m.Noforwards {
		return src, false
	}
	f := tg.ImportFile{ChatID: dialogID(m.PeerID), AccessHash: hash, MessageID: int64(m.ID), Date: int64(m.Date)}
	switch media := m.Media.(type) {
	case *tdtg.MessageMediaDocument:
		doc := messageDocument(m)
		if doc == nil || media.TTLSeconds != 0 {
			return src, false
		}
		f.Size, f.MIME = doc.Size, doc.MimeType
		for _, attr := range doc.Attributes {
			if name, ok := attr.(*tdtg.DocumentAttributeFilename); ok {
				f.Filename = name.FileName
			}
		}
		if f.Filename == "" {
			f.Filename = fmt.Sprintf("document-%d", m.ID)
		}
		src.dc = doc.DCID
		src.location = &tdtg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}
	case *tdtg.MessageMediaPhoto:
		photo, ok := media.Photo.(*tdtg.Photo)
		if !ok || media.TTLSeconds != 0 {
			return src, false
		}
		var thumb string
		for _, variant := range photo.Sizes {
			var size int
			var kind string
			switch p := variant.(type) {
			case *tdtg.PhotoSize:
				size, kind = p.Size, p.Type
			case *tdtg.PhotoSizeProgressive:
				if len(p.Sizes) > 0 {
					size, kind = p.Sizes[len(p.Sizes)-1], p.Type
				}
			}
			if int64(size) > f.Size {
				f.Size, thumb = int64(size), kind
			}
		}
		f.Filename, f.MIME = fmt.Sprintf("photo-%d.jpg", m.ID), "image/jpeg"
		src.dc = photo.DCID
		src.location = &tdtg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference, ThumbSize: thumb}
	default:
		return src, false
	}
	src.file = f
	return src, f.Size > 0 && f.ChatID != 0
}

func (s *Storage) ListChatFiles(ctx context.Context, acct tg.AccountID, chatID, hash, offset int64, limit int) ([]tg.ImportFile, error) {
	var files []tg.ImportFile
	err := s.do(ctx, acct, func(a *account) error {
		if a.bot {
			return tg.ErrForbidden
		}
		seen := make(map[int]bool)
		for _, filter := range []tdtg.MessagesFilterClass{&tdtg.InputMessagesFilterDocument{}, &tdtg.InputMessagesFilterPhotoVideo{}} {
			result, err := a.api.MessagesSearch(ctx, &tdtg.MessagesSearchRequest{Peer: importPeer(chatID, hash), Filter: filter, OffsetID: int(offset), Limit: limit})
			if err != nil {
				return err
			}
			page, ok := result.AsModified()
			if !ok {
				continue
			}
			for _, msg := range page.GetMessages() {
				m, ok := msg.(*tdtg.Message)
				if !ok || seen[m.ID] || dialogID(m.PeerID) != chatID {
					continue
				}
				if src, ok := mediaForImport(m, hash); ok {
					files = append(files, src.file)
					seen[m.ID] = true
				}
			}
		}
		return nil
	})
	slices.SortFunc(files, func(a, b tg.ImportFile) int { return cmp.Compare(b.MessageID, a.MessageID) })
	return files[:min(max(limit, 0), len(files))], err
}

// Bots receive private messages through updates. Retain only metadata for
// the active window and replay it on poll until the database has deduped it.
type botInbox struct {
	until  int64
	retain int64
	files  []sourceMedia
}

// Called with Storage.mu held by the bot update handler.
func (s *Storage) captureInbox(acct tg.AccountID, u tdtg.UpdatesClass) {
	box := s.inboxes[acct]
	if box == nil {
		return
	}
	if time.Now().Unix() > box.until {
		return
	}
	for _, update := range updatesList(u) {
		newMsg, ok := update.(*tdtg.UpdateNewMessage)
		if !ok {
			continue
		}
		m, ok := newMsg.Message.(*tdtg.Message)
		if !ok || m.Out || dialogID(m.PeerID) <= 0 {
			continue
		}
		if _, forwarded := m.GetFwdFrom(); !forwarded {
			continue
		}
		if src, ok := mediaForImport(m, 0); ok {
			if len(box.files) >= 1000 {
				box.files = box.files[1:]
			}
			box.files = append(box.files, src)
		}
	}
}

func (s *Storage) PollBotInbox(ctx context.Context, acct tg.AccountID, since int64) ([]tg.ImportFile, error) {
	var out []tg.ImportFile
	err := s.do(ctx, acct, func(a *account) error {
		if !a.bot {
			return tg.ErrForbidden
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.inboxes == nil {
			s.inboxes = make(map[tg.AccountID]*botInbox)
		}
		box := s.inboxes[acct]
		if box == nil {
			box = &botInbox{}
			s.inboxes[acct] = box
		}
		box.until = max(box.until, since+300)
		box.retain = max(box.retain, box.until+60)
		for _, src := range box.files {
			if src.file.Date >= since {
				out = append(out, src.file)
			}
		}
		return nil
	})
	return out, err
}

// Re-fetch the selected message, including a fresh file reference. A forged
// size must never allow a large copy to bypass quota or truncate a stream.
func (s *Storage) resolveImport(ctx context.Context, a *account, file tg.ImportFile) (sourceMedia, error) {
	// Prefer the file reference supplied in the private bot update. After
	// a restart or a long wait the original message may need a fresh one.
	if a.bot {
		s.mu.Lock()
		if box := s.inboxes[a.id]; box != nil {
			for _, src := range box.files {
				if src.file.ChatID == file.ChatID && src.file.MessageID == file.MessageID && src.file.Size == file.Size {
					box.retain = max(box.retain, time.Now().Unix()+300)
					s.mu.Unlock()
					return src, nil
				}
			}
		}
		s.mu.Unlock()
	}
	ids := []tdtg.InputMessageClass{&tdtg.InputMessageID{ID: int(file.MessageID)}}
	var result tdtg.MessagesMessagesClass
	var err error
	if file.ChatID < -channelBase {
		result, err = a.api.ChannelsGetMessages(ctx, &tdtg.ChannelsGetMessagesRequest{Channel: &tdtg.InputChannel{ChannelID: -channelBase - file.ChatID, AccessHash: file.AccessHash}, ID: ids})
	} else {
		result, err = a.api.MessagesGetMessages(ctx, ids)
	}
	if err != nil {
		return sourceMedia{}, err
	}
	if page, ok := result.AsModified(); ok {
		for _, item := range page.GetMessages() {
			m, ok := item.(*tdtg.Message)
			if !ok || int64(m.ID) != file.MessageID || dialogID(m.PeerID) != file.ChatID {
				continue
			}
			if src, ok := mediaForImport(m, file.AccessHash); ok && src.file.Size == file.Size {
				return src, nil
			}
		}
	}
	return sourceMedia{}, tg.ErrNotFound
}

func (s *Storage) ReadImportFile(ctx context.Context, acct tg.AccountID, file tg.ImportFile, dst io.Writer) error {
	release, err := s.slot(ctx, acct, readLimit)
	if err != nil {
		return err
	}
	defer release()
	return s.do(ctx, acct, func(a *account) error {
		src, err := s.resolveImport(ctx, a, file)
		if err != nil {
			return err
		}
		inv, err := a.files(ctx, src.dc)
		if err != nil {
			return err
		}
		_, err = downloader.NewDownloader().Download(tdtg.NewClient(inv), src.location).WithSize(file.Size).Stream(ctx, dst)
		return err
	})
}

func (s *Storage) CopyImportFile(ctx context.Context, acct tg.AccountID, file tg.ImportFile, target tg.ChannelRef, caption string) (tg.MessageRef, error) {
	var ref tg.MessageRef
	err := s.do(ctx, acct, func(a *account) error {
		src, err := s.resolveImport(ctx, a, file)
		if err != nil {
			return err
		}
		doc, ok := src.location.(*tdtg.InputDocumentFileLocation)
		if !ok { // Storage channels require documents.
			return tg.ErrUnsupported
		}
		media := &tdtg.InputMediaDocument{ID: &tdtg.InputDocument{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}}
		posted, err := s.sendMedia(ctx, a, target.ChannelID, media, caption, 0)
		if !errors.Is(err, tg.ErrOutcomeUnknown) && (errors.Is(err, tg.ErrForbidden) || tgerr.Is(err, "MEDIA_INVALID", "DOCUMENT_INVALID", "CHAT_WRITE_FORBIDDEN", "CHAT_ADMIN_REQUIRED", "CHANNEL_PRIVATE", "FILE_REFERENCE_EXPIRED")) {
			return tg.ErrUnsupported
		}
		ref = posted.Ref
		return err
	})
	return ref, err
}
