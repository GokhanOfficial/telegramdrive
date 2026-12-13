// Package fake is an in-process tg.Storage for tests and for running the UI
// without Telegram credentials.
//
// It enforces the same MTProto rules as the real backend (piece sizes,
// upload.getFile windows, delete batch size, per-account piece limits) so
// callers cannot come to rely on looser behaviour. Like Telegram, SavePiece
// takes totals up to tg.PremiumMaxPieces only from Premium accounts (see
// Options.Self) and up to tg.BotMaxPieces from bots and other users;
// routing parts to a capable account is the caller's job. It is stricter
// than Telegram in one respect: resending a saved piece with different bytes
// fails with tg.ErrPieceMismatch, where Telegram may silently keep the first
// bytes. Any account may
// read, edit, copy and delete any message; channels exist implicitly.
//
// In memory mode (Options.Dir == "") all state, including upload pieces,
// lives in memory and is lost with the Storage.
//
// In directory mode documents are files under Dir/docs and messages live in
// Dir/index.json, so a new Storage over the same Dir sees them again. Upload
// pieces are written straight into Dir/uploads/<acct>-<uploadID>.part at
// their final offsets, and SendDocument renames that file into Dir/docs, so
// a document is never held in memory as a whole. Each upload's received
// pieces and total are recorded in Dir/uploads/<acct>-<uploadID>.json, so,
// like the server, a restart keeps unfinished uploads until they are sent
// or ExpireUploads forgets them; New removes only crash leftovers. File I/O
// runs outside the Storage-wide lock. Use one Storage per Dir; there is no
// cross-process locking.
package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// Options configures a fake Storage.
type Options struct {
	// Dir stores documents and the message index on disk; "" keeps
	// everything in memory.
	Dir string
	// Latency is slept at the start of every call that takes a context; the
	// sleep ends early with the context's error when it is done.
	Latency time.Duration
	// Self is what Self reports per account. Accounts not listed are bots
	// whose user id is the account id.
	Self map[tg.AccountID]tg.SelfInfo
}

// ChannelInfo is what the fake recorded about a channel through
// CreateChannel and AddAdmin.
type ChannelInfo struct {
	Title  string   `json:"title"`
	About  string   `json:"about"`
	Admins []string `json:"admins"` // usernames, in the order added
}

// Stats is a snapshot of the fake's counters.
type Stats struct {
	Calls      map[string]int         // calls per method name, failed ones included
	Uploaded   map[tg.AccountID]int64 // bytes of accepted SavePiece calls
	Downloaded map[tg.AccountID]int64 // bytes returned by ReadRange
}

// failableOps are the method names FailNext accepts.
var failableOps = map[string]bool{
	"ListDialogs": true, "ListChatFiles": true, "PollBotInbox": true, "ReadImportFile": true, "CopyImportFile": true,
	"SavePiece": true, "SendDocument": true, "EditCaption": true, "CopyDocument": true,
	"DeleteMessages": true, "ReadRange": true, "GetMessages": true,
	"SendText": true, "EditText": true, "Pin": true, "Self": true,
	"CreateChannel": true, "AddAdmin": true,
}

// Storage is the fake backend. It is safe for concurrent use.
//
// Lock order: an upload's io lock, then its idx lock, then mu; file I/O
// never runs under mu.
type Storage struct {
	dialogs map[tg.AccountID][]tg.ImportDialog
	imports map[importKey]importSource
	opts    Options
	initErr error // directory mode setup failure, returned by every call

	mu      sync.Mutex
	uploads map[uploadKey]*upload
	expired map[uploadKey]bool
	st      state
	blobs   map[int64][]byte // memory mode documents by doc id
	fail    map[string][]error
	calls   map[string]int
	up      map[tg.AccountID]int64
	down    map[tg.AccountID]int64
}

var _ tg.Storage = (*Storage)(nil)

// Uploads belong to the account (auth key) that saved them, as in MTProto.
type uploadKey struct {
	acct tg.AccountID
	id   int64
}

type upload struct {
	total int
	sizes map[int]int // received piece -> its length; guarded by Storage.mu

	// Memory mode: piece bytes, guarded by Storage.mu.
	data map[int][]byte

	// Directory mode: the part file and its piece index. Piece writes hold
	// io for reading (they touch disjoint ranges); SendDocument and
	// ExpireUploads hold it for writing while they move or remove the
	// files, and set dead so that later writers start a new upload instead
	// of touching a consumed file. idx serializes index writes so that the
	// index never goes back to an older snapshot.
	path string
	meta string
	io   sync.RWMutex
	idx  sync.Mutex
	dead bool // guarded by io
}

// uploadIndex is an upload's persisted piece index.
type uploadIndex struct {
	Account tg.AccountID `json:"account"`
	ID      int64        `json:"id"`
	Total   int          `json:"total"`
	Sizes   map[int]int  `json:"sizes"` // received piece -> its length
}

func (u *upload) size() int64 {
	var n int64
	for _, l := range u.sizes {
		n += int64(l)
	}
	return n
}

// state is everything directory mode persists in index.json.
type state struct {
	LastMsgID     map[int64]int             `json:"last_msg_id"` // per channel
	Messages      map[int64]map[int]*record `json:"messages"`    // channel -> message id
	LastDocID     int64                     `json:"last_doc_id"`
	Pinned        map[int64]int             `json:"pinned"` // channel -> pinned message id
	Channels      map[int64]*ChannelInfo    `json:"channels"`
	LastChannelID int64                     `json:"last_channel_id"`
}

// record is a stored message. Copies share Doc; a document is removed when
// its last message is deleted. Text messages have Doc 0 and keep their
// text in Caption.
type record struct {
	FileName string     `json:"file_name"`
	Caption  string     `json:"caption"`
	Size     int64      `json:"size"`
	Date     time.Time  `json:"date"`
	EditedAt *time.Time `json:"edited_at,omitempty"`
	Doc      int64      `json:"doc"`
}

// New returns a fake Storage. In directory mode an unusable Dir or corrupt
// index makes every call fail with the setup error.
func New(opts Options) *Storage {
	s := &Storage{
		dialogs: make(map[tg.AccountID][]tg.ImportDialog), imports: make(map[importKey]importSource),
		opts:    opts,
		uploads: map[uploadKey]*upload{},
		expired: map[uploadKey]bool{},
		st: state{
			LastMsgID: map[int64]int{},
			Messages:  map[int64]map[int]*record{},
			Pinned:    map[int64]int{},
			Channels:  map[int64]*ChannelInfo{},
		},
		blobs: map[int64][]byte{},
		fail:  map[string][]error{},
		calls: map[string]int{},
		up:    map[tg.AccountID]int64{},
		down:  map[tg.AccountID]int64{},
	}
	if opts.Dir != "" {
		s.initErr = s.load()
	}
	return s
}

// FailNext makes the next call of method op return err instead of running.
// Calls queue up: FailNext twice fails the next two calls. It panics on an
// unknown op name so that a typo cannot silently disable an injection.
func (s *Storage) FailNext(op string, err error) {
	if !failableOps[op] {
		panic("fake: FailNext: unknown op " + strconv.Quote(op))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail[op] = append(s.fail[op], err)
}

// ExpireUploads forgets all saved, unsent upload pieces (and their files and
// indexes); sending them fails with tg.ErrUploadExpired.
func (s *Storage) ExpireUploads() {
	s.mu.Lock()
	gone := make([]*upload, 0, len(s.uploads))
	for k, u := range s.uploads {
		s.expired[k] = true
		gone = append(gone, u)
	}
	clear(s.uploads)
	s.mu.Unlock()
	for _, u := range gone {
		u.io.Lock()
		u.dead = true
		if u.path != "" {
			// A leftover part file without its index is removed by the
			// next New; an index without its part file is dropped there.
			_ = os.Remove(u.meta)
			_ = os.Remove(u.path)
		}
		u.io.Unlock()
	}
}

// Stats returns a snapshot of the counters.
func (s *Storage) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{Calls: maps.Clone(s.calls), Uploaded: maps.Clone(s.up), Downloaded: maps.Clone(s.down)}
}

// begin runs the per-call prelude: count, latency, context, injected failure.
func (s *Storage) begin(ctx context.Context, op string) error {
	s.mu.Lock()
	s.calls[op]++
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.opts.Latency > 0 {
		t := time.NewTimer(s.opts.Latency)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	s.mu.Lock()
	q := s.fail[op]
	var injected error
	if len(q) > 0 {
		injected = q[0]
		s.fail[op] = q[1:]
	}
	s.mu.Unlock()
	if injected != nil {
		return injected
	}
	return s.initErr
}

// NewUploadID returns a random non-zero id, as MTProto clients do.
func (s *Storage) NewUploadID() int64 {
	s.mu.Lock()
	s.calls["NewUploadID"]++
	s.mu.Unlock()
	for {
		if id := rand.Int64(); id != 0 {
			return id
		}
	}
}

// SavePiece implements tg.Storage. Resending a saved piece with identical
// bytes is a no-op; with different bytes it fails with tg.ErrPieceMismatch.
func (s *Storage) SavePiece(ctx context.Context, acct tg.AccountID, uploadID int64, piece, totalPieces int, data []byte) error {
	if err := s.begin(ctx, "SavePiece"); err != nil {
		return err
	}
	if limit := s.maxPieces(acct); totalPieces < 1 || totalPieces > limit {
		return fmt.Errorf("%w: total %d outside 1..%d for account %d", tg.ErrBadPiece, totalPieces, limit, acct)
	}
	if piece < 0 || piece >= totalPieces {
		return fmt.Errorf("%w: piece %d outside 0..%d", tg.ErrBadPiece, piece, totalPieces-1)
	}
	if piece < totalPieces-1 && len(data) != tg.PieceSize {
		return fmt.Errorf("%w: non-last piece %d has %d bytes, want %d", tg.ErrBadPiece, piece, len(data), tg.PieceSize)
	}
	if len(data) < 1 || len(data) > tg.PieceSize {
		return fmt.Errorf("%w: piece %d has %d bytes, want 1..%d", tg.ErrBadPiece, piece, len(data), tg.PieceSize)
	}
	k := uploadKey{acct, uploadID}

	if s.opts.Dir == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		u, err := s.uploadFor(k, totalPieces)
		if err != nil {
			return err
		}
		if old, ok := u.data[piece]; ok && !bytes.Equal(old, data) {
			return pieceMismatch(piece)
		}
		u.data[piece] = append([]byte(nil), data...)
		u.sizes[piece] = len(data)
		s.up[acct] += int64(len(data))
		return nil
	}

	for {
		s.mu.Lock()
		u, err := s.uploadFor(k, totalPieces)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		u.io.RLock()
		if u.dead { // sent or expired since the lookup: start a new upload
			u.io.RUnlock()
			continue
		}
		s.mu.Lock()
		n, saved := u.sizes[piece]
		s.mu.Unlock()
		if saved {
			err = checkSavedPiece(u.path, piece, n, data)
		}
		if err == nil {
			err = writePiece(u.path, piece, totalPieces, data)
		}
		if err == nil {
			err = s.recordPiece(k, u, piece, len(data))
		}
		u.io.RUnlock()
		return err
	}
}

// recordPiece persists u's index with piece received, then marks it
// received. Callers hold u.io for reading.
func (s *Storage) recordPiece(k uploadKey, u *upload, piece, n int) error {
	u.idx.Lock()
	defer u.idx.Unlock()
	s.mu.Lock()
	ix := uploadIndex{Account: k.acct, ID: k.id, Total: u.total, Sizes: maps.Clone(u.sizes)}
	s.mu.Unlock()
	ix.Sizes[piece] = n
	if err := writeJSON(u.meta, &ix); err != nil {
		return err
	}
	s.mu.Lock()
	u.sizes[piece] = n
	s.up[k.acct] += int64(n)
	s.mu.Unlock()
	return nil
}

// uploadFor returns k's upload, creating it, and checks its piece total.
// Callers hold mu.
func (s *Storage) uploadFor(k uploadKey, total int) (*upload, error) {
	u := s.uploads[k]
	if u == nil {
		u = s.newUpload(k, total)
		s.uploads[k] = u
		delete(s.expired, k) // a new upload under a forgotten id starts afresh
		return u, nil
	}
	if u.total != total {
		return nil, fmt.Errorf("%w: total %d, earlier pieces said %d", tg.ErrBadPiece, total, u.total)
	}
	return u, nil
}

// newUpload returns an empty upload for k.
func (s *Storage) newUpload(k uploadKey, total int) *upload {
	u := &upload{total: total, sizes: map[int]int{}}
	if s.opts.Dir == "" {
		u.data = map[int][]byte{}
		return u
	}
	base := filepath.Join(s.opts.Dir, "uploads", fmt.Sprintf("%d-%d", k.acct, k.id))
	u.path, u.meta = base+".part", base+".json"
	return u
}

// pieceMismatch is the error of a resend with different bytes. Telegram
// would silently keep the first bytes (see tg.ErrPieceMismatch).
func pieceMismatch(piece int) error {
	return fmt.Errorf("%w: piece %d", tg.ErrPieceMismatch, piece)
}

// checkSavedPiece compares data with the n bytes saved for piece.
func checkSavedPiece(path string, piece, n int, data []byte) error {
	if n != len(data) {
		return pieceMismatch(piece)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("fake: open upload: %w", err)
	}
	defer f.Close()
	old := make([]byte, n)
	if _, err := f.ReadAt(old, int64(piece)*tg.PieceSize); err != nil {
		return fmt.Errorf("fake: read upload: %w", err)
	}
	if !bytes.Equal(old, data) {
		return pieceMismatch(piece)
	}
	return nil
}

// writePiece writes a piece at its final offset in the part file. The last
// piece also fixes the file length, so re-sending it shorter truncates.
func writePiece(path string, piece, total int, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("fake: open upload: %w", err)
	}
	off := int64(piece) * tg.PieceSize
	_, err = f.WriteAt(data, off)
	if err == nil && piece == total-1 {
		err = f.Truncate(off + int64(len(data)))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("fake: write upload: %w", err)
	}
	return nil
}

// checkSendable reports why u (k's upload, possibly nil) cannot be sent with
// totalPieces pieces. Callers hold mu.
func (s *Storage) checkSendable(k uploadKey, u *upload, totalPieces int) error {
	switch {
	case u == nil && s.expired[k]:
		return tg.ErrUploadExpired
	case u == nil:
		return fmt.Errorf("%w: no pieces saved", tg.ErrUploadIncomplete)
	case u.total != totalPieces:
		return fmt.Errorf("%w: %d pieces requested, upload has %d", tg.ErrUploadIncomplete, totalPieces, u.total)
	case len(u.sizes) != u.total:
		return fmt.Errorf("%w: %d of %d pieces saved", tg.ErrUploadIncomplete, len(u.sizes), u.total)
	}
	return nil
}

// SendDocument implements tg.Storage. A successful send consumes the upload.
func (s *Storage) SendDocument(ctx context.Context, acct tg.AccountID, peer tg.Peer, uploadID int64, totalPieces int, fileName, caption string) (tg.Message, error) {
	if err := s.begin(ctx, "SendDocument"); err != nil {
		return tg.Message{}, err
	}
	k := uploadKey{acct, uploadID}

	if s.opts.Dir == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		u := s.uploads[k]
		if err := s.checkSendable(k, u, totalPieces); err != nil {
			return tg.Message{}, err
		}
		data := make([]byte, 0, u.size())
		for i := range u.total {
			data = append(data, u.data[i]...)
		}
		s.st.LastDocID++
		doc := s.st.LastDocID
		s.blobs[doc] = data
		m, err := s.addMessage(peer.ChannelID, &record{FileName: fileName, Caption: caption, Size: int64(len(data)), Doc: doc})
		if err != nil {
			delete(s.blobs, doc)
			return tg.Message{}, err
		}
		delete(s.uploads, k)
		return m, nil
	}

	for {
		s.mu.Lock()
		u := s.uploads[k]
		err := s.checkSendable(k, u, totalPieces)
		s.mu.Unlock()
		if err != nil {
			return tg.Message{}, err
		}

		// Exclude piece writers, then claim the upload if it is still
		// current and complete.
		u.io.Lock()
		s.mu.Lock()
		if s.uploads[k] != u { // expired or sent meanwhile: re-evaluate
			s.mu.Unlock()
			u.io.Unlock()
			continue
		}
		if err := s.checkSendable(k, u, totalPieces); err != nil {
			s.mu.Unlock()
			u.io.Unlock()
			return tg.Message{}, err
		}
		delete(s.uploads, k)
		u.dead = true
		s.st.LastDocID++
		doc := s.st.LastDocID
		size := u.size()
		s.mu.Unlock()

		path := s.docPath(doc)
		if err := os.Rename(u.path, path); err != nil {
			s.mu.Lock()
			if s.uploads[k] == nil && !s.expired[k] {
				s.uploads[k] = u
				u.dead = false
			}
			s.mu.Unlock()
			u.io.Unlock()
			return tg.Message{}, fmt.Errorf("fake: store document: %w", err)
		}
		_ = os.Remove(u.meta) // New drops an index whose part file is gone
		u.io.Unlock()

		s.mu.Lock()
		m, err := s.addMessage(peer.ChannelID, &record{FileName: fileName, Caption: caption, Size: size, Doc: doc})
		s.mu.Unlock()
		if err != nil {
			_ = os.Remove(path) // the upload is consumed; the caller uploads again
			return tg.Message{}, err
		}
		return m, nil
	}
}

// EditCaption implements tg.Storage.
func (s *Storage) EditCaption(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, caption string) error {
	return s.edit(ctx, "EditCaption", ref, caption)
}

// EditText implements tg.Storage. As in MTProto, it edits a text message's
// text or a document's caption alike.
func (s *Storage) EditText(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, text string) error {
	return s.edit(ctx, "EditText", ref, text)
}

func (s *Storage) edit(ctx context.Context, op string, ref tg.MessageRef, text string) error {
	if err := s.begin(ctx, op); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.st.Messages[ref.Channel][ref.MessageID]
	if r == nil {
		return tg.ErrNotFound
	}
	old, oldEdit := r.Caption, r.EditedAt
	if old == text {
		return nil
	}
	now := time.Now().UTC().Truncate(time.Second)
	r.Caption, r.EditedAt = text, &now
	if err := s.save(); err != nil {
		r.Caption, r.EditedAt = old, oldEdit
		return err
	}
	return nil
}

// SendText implements tg.Storage.
func (s *Storage) SendText(ctx context.Context, acct tg.AccountID, peer tg.Peer, text string) (tg.Message, error) {
	if err := s.begin(ctx, "SendText"); err != nil {
		return tg.Message{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addMessage(peer.ChannelID, &record{Caption: text})
}

// Pin implements tg.Storage. Pinned reports the result.
func (s *Storage) Pin(ctx context.Context, acct tg.AccountID, ref tg.MessageRef) error {
	if err := s.begin(ctx, "Pin"); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.Messages[ref.Channel][ref.MessageID] == nil {
		return tg.ErrNotFound
	}
	old, had := s.st.Pinned[ref.Channel]
	s.st.Pinned[ref.Channel] = ref.MessageID
	if err := s.save(); err != nil {
		if had {
			s.st.Pinned[ref.Channel] = old
		} else {
			delete(s.st.Pinned, ref.Channel)
		}
		return err
	}
	return nil
}

// Pinned returns the channel's pinned message id, or 0.
func (s *Storage) Pinned(channel int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Pinned[channel]
}

// Self implements tg.Storage from Options.Self.
func (s *Storage) Self(ctx context.Context, acct tg.AccountID) (tg.SelfInfo, error) {
	if err := s.begin(ctx, "Self"); err != nil {
		return tg.SelfInfo{}, err
	}
	return s.self(acct), nil
}

// maxPieces is the piece limit of the account's uploads.
func (s *Storage) maxPieces(acct tg.AccountID) int {
	if s.self(acct).Premium {
		return tg.PremiumMaxPieces
	}
	return tg.BotMaxPieces
}

func (s *Storage) self(acct tg.AccountID) tg.SelfInfo {
	if info, ok := s.opts.Self[acct]; ok {
		return info
	}
	return tg.SelfInfo{ID: int64(acct), Bot: true}
}

// firstChannelID is above the ids tests use for implicit channels.
const firstChannelID = 1_000_000_000

// CreateChannel implements tg.Storage. Bot accounts (see Options.Self) get
// tg.ErrForbidden; others get a channel id no message or channel uses yet.
func (s *Storage) CreateChannel(ctx context.Context, acct tg.AccountID, title, about string) (tg.Peer, error) {
	if err := s.begin(ctx, "CreateChannel"); err != nil {
		return tg.Peer{}, err
	}
	if s.self(acct).Bot {
		return tg.Peer{}, fmt.Errorf("%w: account %d is a bot and cannot create channels", tg.ErrForbidden, acct)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.st.LastChannelID
	id := max(last, firstChannelID-1) + 1
	for s.channelUsed(id) {
		id++
	}
	s.st.LastChannelID = id
	s.st.Channels[id] = &ChannelInfo{Title: title, About: about}
	if err := s.save(); err != nil {
		delete(s.st.Channels, id)
		s.st.LastChannelID = last
		return tg.Peer{}, err
	}
	return tg.Peer{ChannelID: id}, nil
}

// channelUsed reports whether any state mentions channel id. Callers hold mu.
func (s *Storage) channelUsed(id int64) bool {
	_, msgs := s.st.LastMsgID[id]
	_, info := s.st.Channels[id]
	return msgs || info
}

// AddAdmin implements tg.Storage by recording the username; the fake does
// not enforce admin rights. Channel reports the result.
func (s *Storage) AddAdmin(ctx context.Context, acct tg.AccountID, peer tg.Peer, username string) error {
	if err := s.begin(ctx, "AddAdmin"); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.st.Channels[peer.ChannelID]
	if info != nil && slices.Contains(info.Admins, username) {
		return nil
	}
	if info == nil {
		info = &ChannelInfo{}
		s.st.Channels[peer.ChannelID] = info
	}
	info.Admins = append(info.Admins, username)
	if err := s.save(); err != nil {
		info.Admins = info.Admins[:len(info.Admins)-1]
		if len(info.Admins) == 0 && info.Title == "" && info.About == "" {
			delete(s.st.Channels, peer.ChannelID)
		}
		return err
	}
	return nil
}

// Channel returns what CreateChannel and AddAdmin recorded for channel.
func (s *Storage) Channel(channel int64) (ChannelInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.st.Channels[channel]
	if info == nil {
		return ChannelInfo{}, false
	}
	out := *info
	out.Admins = slices.Clone(info.Admins)
	return out, true
}

// CopyDocument implements tg.Storage. The copy shares the stored document
// and keeps the source's file name.
func (s *Storage) CopyDocument(ctx context.Context, acct tg.AccountID, src tg.MessageRef, dst tg.Peer, caption string) (tg.Message, error) {
	if err := s.begin(ctx, "CopyDocument"); err != nil {
		return tg.Message{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.st.Messages[src.Channel][src.MessageID]
	if r == nil {
		return tg.Message{}, tg.ErrNotFound
	}
	if r.Doc == 0 {
		return tg.Message{}, fmt.Errorf("%w: message %d has no document", tg.ErrNotFound, src.MessageID)
	}
	return s.addMessage(dst.ChannelID, &record{FileName: r.FileName, Caption: caption, Size: r.Size, Doc: r.Doc})
}

// DeleteMessages implements tg.Storage.
func (s *Storage) DeleteMessages(ctx context.Context, acct tg.AccountID, channel int64, ids []int) error {
	if err := s.begin(ctx, "DeleteMessages"); err != nil {
		return err
	}
	if len(ids) > tg.MaxDeleteIDs {
		return fmt.Errorf("%w: %d ids, limit %d", tg.ErrTooManyIDs, len(ids), tg.MaxDeleteIDs)
	}
	s.mu.Lock()
	msgs := s.st.Messages[channel]
	removed := map[int]*record{}
	for _, id := range ids {
		if r := msgs[id]; r != nil {
			removed[id] = r
			delete(msgs, id)
		}
	}
	if len(removed) == 0 {
		s.mu.Unlock()
		return nil
	}
	pinned, unpin := s.st.Pinned[channel], false
	if removed[pinned] != nil {
		delete(s.st.Pinned, channel)
		unpin = true
	}
	if err := s.save(); err != nil {
		maps.Copy(msgs, removed)
		if unpin {
			s.st.Pinned[channel] = pinned
		}
		s.mu.Unlock()
		return err
	}
	var files []string
	for _, r := range removed {
		if r.Doc == 0 || s.docReferenced(r.Doc) {
			continue
		}
		if s.opts.Dir == "" {
			delete(s.blobs, r.Doc)
		} else {
			files = append(files, s.docPath(r.Doc))
		}
	}
	s.mu.Unlock()
	// No message references these documents any more, so nothing can open
	// them anew; a reader that already has one open keeps its handle.
	for _, f := range files {
		_ = os.Remove(f) // a leftover file only leaks disk space
	}
	return nil
}

// ReadRange implements tg.Storage.
func (s *Storage) ReadRange(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	if err := s.begin(ctx, "ReadRange"); err != nil {
		return nil, err
	}
	if err := checkWindow(offset, limit); err != nil {
		return nil, err
	}
	s.mu.Lock()
	r := s.st.Messages[ref.Channel][ref.MessageID]
	if r == nil {
		s.mu.Unlock()
		return nil, tg.ErrNotFound
	}
	if r.Doc == 0 {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: message %d has no document", tg.ErrNotFound, ref.MessageID)
	}
	n := max(0, min(int64(limit), r.Size-offset))
	out := make([]byte, n)
	if s.opts.Dir == "" {
		if n > 0 {
			copy(out, s.blobs[r.Doc][offset:])
		}
		s.down[acct] += n
		s.mu.Unlock()
		return out, nil
	}
	path := s.docPath(r.Doc)
	s.mu.Unlock()

	if n > 0 {
		if err := readFileAt(path, out, offset); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.down[acct] += n
	s.mu.Unlock()
	return out, nil
}

// readFileAt fills dst from path at offset. A missing file means the
// message was deleted concurrently.
func readFileAt(path string, dst []byte, offset int64) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return tg.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("fake: open document: %w", err)
	}
	defer f.Close()
	if _, err := f.ReadAt(dst, offset); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("fake: read document: %w", err)
	}
	return nil
}

// checkWindow applies the upload.getFile offset/limit rules.
func checkWindow(offset int64, limit int) error {
	switch {
	case offset < 0 || offset%tg.ReadAlign != 0:
		return fmt.Errorf("%w: offset %d not a non-negative multiple of %d", tg.ErrBadRange, offset, tg.ReadAlign)
	case limit <= 0 || limit > tg.MaxReadLimit || limit%tg.ReadAlign != 0 || tg.MaxReadLimit%limit != 0:
		return fmt.Errorf("%w: limit %d must be a multiple of %d dividing %d", tg.ErrBadRange, limit, tg.ReadAlign, tg.MaxReadLimit)
	case offset/tg.MaxReadLimit != (offset+int64(limit)-1)/tg.MaxReadLimit:
		return fmt.Errorf("%w: window %d+%d crosses a %d boundary", tg.ErrBadRange, offset, limit, tg.MaxReadLimit)
	}
	return nil
}

// GetMessages implements tg.Storage.
func (s *Storage) GetMessages(ctx context.Context, acct tg.AccountID, channel int64, ids []int) ([]tg.Message, error) {
	if err := s.begin(ctx, "GetMessages"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []tg.Message{}
	for _, id := range ids {
		if r := s.st.Messages[channel][id]; r != nil {
			out = append(out, toMessage(channel, id, r))
		}
	}
	return out, nil
}

func toMessage(channel int64, id int, r *record) tg.Message {
	m := tg.Message{
		Ref:      tg.MessageRef{Channel: channel, MessageID: id},
		Text:     r.Caption,
		Date:     r.Date,
		EditedAt: r.EditedAt,
	}
	if r.Doc != 0 {
		m.HasDocument = true
		m.FileName, m.Size, m.Caption = r.FileName, r.Size, r.Caption
	}
	return m
}

// addMessage posts r under the channel's next message id. Callers hold mu.
func (s *Storage) addMessage(channel int64, r *record) (tg.Message, error) {
	r.Date = time.Now().UTC().Truncate(time.Second) // Telegram dates have second precision
	id := s.st.LastMsgID[channel] + 1
	msgs := s.st.Messages[channel]
	if msgs == nil {
		msgs = map[int]*record{}
		s.st.Messages[channel] = msgs
	}
	s.st.LastMsgID[channel] = id
	msgs[id] = r
	if err := s.save(); err != nil {
		delete(msgs, id)
		s.st.LastMsgID[channel] = id - 1
		return tg.Message{}, err
	}
	return toMessage(channel, id, r), nil
}

// docReferenced reports whether any message still uses doc. Callers hold mu.
func (s *Storage) docReferenced(doc int64) bool {
	for _, msgs := range s.st.Messages {
		for _, r := range msgs {
			if r.Doc == doc {
				return true
			}
		}
	}
	return false
}

// Directory mode files.

func (s *Storage) docPath(doc int64) string {
	return filepath.Join(s.opts.Dir, "docs", strconv.FormatInt(doc, 10))
}

func (s *Storage) indexPath() string { return filepath.Join(s.opts.Dir, "index.json") }

// load prepares Dir: restores unfinished uploads and reads the index.
func (s *Storage) load() error {
	uploads := filepath.Join(s.opts.Dir, "uploads")
	for _, d := range []string{uploads, filepath.Join(s.opts.Dir, "docs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("fake: create dir: %w", err)
		}
	}
	if err := s.loadUploads(uploads); err != nil {
		return err
	}
	b, err := os.ReadFile(s.indexPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fake: read index: %w", err)
	}
	if err := json.Unmarshal(b, &s.st); err != nil {
		return fmt.Errorf("fake: parse index: %w", err)
	}
	if s.st.LastMsgID == nil {
		s.st.LastMsgID = map[int64]int{}
	}
	if s.st.Messages == nil {
		s.st.Messages = map[int64]map[int]*record{}
	}
	if s.st.Pinned == nil {
		s.st.Pinned = map[int64]int{}
	}
	if s.st.Channels == nil {
		s.st.Channels = map[int64]*ChannelInfo{}
	}
	return nil
}

// loadUploads restores the unfinished uploads in dir. It removes crash
// leftovers: temporary files, part files without an index (no piece was
// recorded) and indexes without a part file (sent before the index was
// removed).
func (s *Storage) loadUploads(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("fake: read uploads: %w", err)
	}
	live := map[string]bool{}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch filepath.Ext(e.Name()) {
		case ".tmp":
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("fake: remove stale upload file: %w", err)
			}
		case ".json":
			k, u, err := s.readUpload(path)
			if err != nil {
				return err
			}
			_, err = os.Stat(u.path)
			if errors.Is(err, fs.ErrNotExist) {
				if err := os.Remove(path); err != nil {
					return fmt.Errorf("fake: remove stale upload file: %w", err)
				}
				continue
			}
			if err != nil {
				return fmt.Errorf("fake: stat upload: %w", err)
			}
			s.uploads[k] = u
			live[u.path] = true
		}
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if filepath.Ext(path) == ".part" && !live[path] {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("fake: remove stale upload file: %w", err)
			}
		}
	}
	return nil
}

// readUpload reads and checks an upload index.
func (s *Storage) readUpload(path string) (uploadKey, *upload, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return uploadKey{}, nil, fmt.Errorf("fake: read upload index: %w", err)
	}
	var ix uploadIndex
	if err := json.Unmarshal(b, &ix); err != nil {
		return uploadKey{}, nil, fmt.Errorf("fake: parse upload index %s: %w", filepath.Base(path), err)
	}
	k := uploadKey{ix.Account, ix.ID}
	u := s.newUpload(k, ix.Total)
	bad := u.meta != path || ix.Total < 1 || ix.Total > tg.PremiumMaxPieces
	for piece, n := range ix.Sizes {
		last := piece == ix.Total-1
		bad = bad || piece < 0 || piece >= ix.Total || n < 1 || n > tg.PieceSize || (!last && n != tg.PieceSize)
	}
	if bad {
		return uploadKey{}, nil, fmt.Errorf("fake: invalid upload index %s", filepath.Base(path))
	}
	if ix.Sizes != nil {
		u.sizes = ix.Sizes
	}
	return k, u, nil
}

// save persists the index in directory mode. Callers hold mu.
func (s *Storage) save() error {
	if s.opts.Dir == "" {
		return nil
	}
	return writeJSON(s.indexPath(), &s.st)
}

// writeJSON replaces path with v's JSON through a temporary file, so a
// crash leaves either the old or the new contents.
func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("fake: encode %s: %w", filepath.Base(path), err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("fake: write %s: %w", filepath.Base(path), err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("fake: write %s: %w", filepath.Base(path), err)
	}
	return nil
}
