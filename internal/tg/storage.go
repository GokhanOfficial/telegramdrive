// Package tg defines Storage, the single seam through which TelegramDrive
// talks to Telegram. File parts are stored as documents in channels.
//
// The contract mirrors MTProto rather than a convenient blob store:
//   - uploads are sent piece by piece (upload.saveBigFilePart), every piece
//     exactly PieceSize bytes except the last, then turned into a message
//     (messages.sendMedia with inputFileBig);
//   - downloads use upload.getFile windows (see ReadRange);
//   - message deletion takes at most MaxDeleteIDs ids per call.
//
// Channel ids (Peer.ChannelID, MessageRef.Channel, the channel arguments of
// DeleteMessages and GetMessages) are Telegram channel ids in their bare
// positive form (as in channels.telegram_id), never database row ids.
//
// tgtest.RunContract checks an implementation against these rules; the fake
// backend and the MTProto backend must both pass it.
package tg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// AccountID identifies a configured Telegram account (bot or user session).
type AccountID int64

// Peer is a channel that stores documents. ChannelID is the bare positive
// Telegram channel id (not a database id). Access hashes are resolved by the
// implementation per account.
type Peer struct{ ChannelID int64 }

// MessageRef addresses one message in a channel. Channel is the bare
// positive Telegram channel id (not a database id). Message ids are per
// channel.
type MessageRef struct {
	Channel   int64
	MessageID int
}

// ChannelError identifies the channel whose operation a storage call failed.
type ChannelError struct {
	ChannelID int64
	Cause     error
}

func (e ChannelError) Error() string { return fmt.Sprintf("channel %d: %v", e.ChannelID, e.Cause) }
func (e ChannelError) Unwrap() error { return e.Cause }

// Message is a channel message: a document (HasDocument) or a plain text
// message (SendText). FileName, Size and Caption are set only for
// documents; Text is the message text, which for a document is its caption.
type Message struct {
	Ref         MessageRef
	FileName    string
	Size        int64 // document size in bytes
	Caption     string
	Text        string
	HasDocument bool
	Date        time.Time
	EditedAt    *time.Time
}

// SelfInfo describes the Telegram user behind an account.
type SelfInfo struct {
	ID       int64
	Username string
	Bot      bool
	Premium  bool
}

// Upload limits (upload.saveBigFilePart).
const (
	// PieceSize is the size of every upload piece except the last, which is
	// 1..PieceSize bytes.
	PieceSize = 524288
	// BotMaxPieces is the most pieces a bot or a non-Premium user session
	// may upload per document.
	BotMaxPieces = 4000
	// PremiumMaxPieces is the most pieces a Premium user session may upload
	// per document. SavePiece rejects totals above the account's limit;
	// routing parts to an account class that may upload them is the
	// caller's job.
	PremiumMaxPieces = 8000
)

// Download window rules (upload.getFile), enforced by ReadRange.
const (
	// ReadAlign divides every ReadRange offset and limit.
	ReadAlign = 4096
	// MaxReadLimit is the largest ReadRange limit. A limit must divide it and
	// a window must not cross a MaxReadLimit boundary.
	MaxReadLimit = 1 << 20
	// MaxConcurrentReads is how many ReadRange calls an account should have in
	// flight. More draw flood waits (docs/telegram-limits.md).
	MaxConcurrentReads = 4
)

// MaxDeleteIDs is the most message ids DeleteMessages accepts per call.
const MaxDeleteIDs = 100

var (
	// ErrUploadIncomplete: SendDocument found pieces missing or a piece total
	// that differs from the saved pieces (FILE_PARTS_INVALID,
	// FILE_PART_X_MISSING).
	ErrUploadIncomplete = errors.New("tg: upload incomplete")
	// ErrUploadExpired: the server forgot the saved pieces; upload again under
	// a new upload id.
	ErrUploadExpired = errors.New("tg: upload expired")
	// ErrNotFound: the referenced message or channel does not exist.
	ErrNotFound = errors.New("tg: not found")
	// ErrForbidden: the account may not perform the operation on the channel.
	ErrForbidden = errors.New("tg: forbidden")
	// ErrBadPiece: SavePiece got an out-of-range index, a wrong piece size, a
	// piece total above the account's limit (BotMaxPieces, or
	// PremiumMaxPieces for Premium users) or one inconsistent with earlier
	// pieces of the same upload.
	ErrBadPiece = errors.New("tg: bad upload piece")
	// ErrPieceMismatch: SavePiece got a piece that was saved before with
	// different bytes. Only the fake (a diagnostic for tests) reports it:
	// real Telegram silently keeps the first bytes once the piece's 1 MiB
	// pair is complete, so a non-deterministic resend would corrupt the
	// document unnoticed.
	ErrPieceMismatch = errors.New("tg: resent piece differs from the saved one")
	// ErrBadRange: ReadRange got a window violating the upload.getFile rules.
	ErrBadRange = errors.New("tg: bad read range")
	// ErrTooManyIDs: more than MaxDeleteIDs ids in one DeleteMessages call.
	ErrTooManyIDs = errors.New("tg: too many message ids")
	// ErrAuthRevoked: the account's authorization is gone (logged out,
	// revoked or duplicated elsewhere); the account is unusable until it is
	// signed in again.
	ErrAuthRevoked = errors.New("tg: account authorization revoked")
	// ErrOutcomeUnknown: the request may or may not have taken effect, e.g.
	// a send whose earlier attempt reached Telegram (RANDOM_ID_DUPLICATE).
	// Callers reconcile by reading the channel rather than retrying blindly.
	ErrOutcomeUnknown = errors.New("tg: request outcome unknown")
)

// FloodWait is Telegram's FLOOD_WAIT_X: retry after Seconds seconds.
type FloodWait struct {
	Seconds int
	Type    string // RPC error type, if supplied by the backend
}

func (e FloodWait) Error() string {
	kind := e.Type
	if kind == "" {
		kind = "FLOOD_WAIT"
	}
	return fmt.Sprintf("tg: %s_%d", kind, e.Seconds)
}

// RetryDelay is how long to wait before retrying. It lets the jobs worker
// reschedule a handler that returns a (wrapped) FloodWait without counting
// an attempt, without jobs importing this package.
func (e FloodWait) RetryDelay() time.Duration { return time.Duration(e.Seconds) * time.Second }

// Storage performs all Telegram I/O. Implementations are safe for concurrent
// use.
type Storage interface {
	// NewUploadID returns a fresh client-chosen upload (file) id.
	NewUploadID() int64

	// SavePiece stores piece number piece (0-based) of an upload of
	// totalPieces pieces. Pieces may arrive in any order and may be re-sent,
	// but a re-sent piece MUST carry exactly the bytes sent before: Telegram
	// ignores a re-sent piece once both pieces of its 1 MiB pair (2k, 2k+1)
	// are saved, so the outcome of re-sending different bytes is undefined.
	// Uploads belong to the account that saved them. Invalid pieces fail
	// with ErrBadPiece, including a totalPieces above the account's limit
	// (BotMaxPieces for bots and non-Premium users, PremiumMaxPieces for
	// Premium users) and one that differs from earlier pieces of the same
	// upload. The server only checks consistency of totals at send time, so
	// that detection is client-side bookkeeping every backend must
	// implement.
	SavePiece(ctx context.Context, acct AccountID, uploadID int64, piece, totalPieces int, data []byte) error

	// SendDocument turns a completed upload into a document message in peer.
	// It fails with ErrUploadIncomplete if pieces are missing or totalPieces
	// differs from the saved pieces, and ErrUploadExpired if the server
	// forgot them. Callers must not reuse an upload id after a successful
	// send.
	SendDocument(ctx context.Context, acct AccountID, peer Peer, uploadID int64, totalPieces int, fileName, caption string) (Message, error)

	// EditCaption replaces a message's caption. ErrNotFound if it is gone.
	EditCaption(ctx context.Context, acct AccountID, ref MessageRef, caption string) error

	// CopyDocument posts src's document as a new message in dst with the
	// given caption, without re-uploading. The copy keeps src's FileName
	// (re-sending an existing document cannot rename it). The copy is
	// independent: deleting src keeps it readable. ErrNotFound if src is gone.
	CopyDocument(ctx context.Context, acct AccountID, src MessageRef, dst Peer, caption string) (Message, error)

	// DeleteMessages deletes up to MaxDeleteIDs messages of a channel (more
	// fail with ErrTooManyIDs). Ids that do not exist are not errors.
	DeleteMessages(ctx context.Context, acct AccountID, channel int64, ids []int) error

	// ReadRange reads up to limit bytes of ref's document from offset,
	// following upload.getFile rules: offset >= 0 and offset%ReadAlign == 0,
	// 0 < limit <= MaxReadLimit, limit%ReadAlign == 0, MaxReadLimit%limit
	// == 0, and the window [offset, offset+limit) does not cross a
	// MaxReadLimit boundary. Violations fail with ErrBadRange. Fewer bytes
	// (possibly none) are returned at end of file. ErrNotFound if ref is gone.
	// Backends may cache a document's location: a deletion made through
	// another client (or another Storage) may then be observed only after
	// up to the backend's cache TTL (gotd: 30 min), during which the deleted
	// document stays readable. A read never returns another message's
	// bytes.
	ReadRange(ctx context.Context, acct AccountID, ref MessageRef, offset int64, limit int) ([]byte, error)

	// GetMessages returns the messages with the given ids in request order,
	// text messages included (HasDocument false); ids that do not exist are
	// omitted.
	GetMessages(ctx context.Context, acct AccountID, channel int64, ids []int) ([]Message, error)

	// SendText posts a plain text message (HasDocument false) in peer.
	SendText(ctx context.Context, acct AccountID, peer Peer, text string) (Message, error)

	// EditText replaces a message's text (a document's caption). Setting the
	// current text again is not an error. ErrNotFound if it is gone.
	EditText(ctx context.Context, acct AccountID, ref MessageRef, text string) error

	// Pin pins a message in its channel without notifying members.
	// ErrNotFound if it is gone.
	Pin(ctx context.Context, acct AccountID, ref MessageRef) error

	// Self describes the account's own Telegram user.
	Self(ctx context.Context, acct AccountID) (SelfInfo, error)

	// CreateChannel creates a private broadcast channel owned by the
	// account. Bots cannot create channels: ErrForbidden.
	CreateChannel(ctx context.Context, acct AccountID, title, about string) (Peer, error)

	// AddAdmin makes the user with the given username an admin of peer who
	// may post, edit, delete and pin messages.
	AddAdmin(ctx context.Context, acct AccountID, peer Peer, username string) error
}

// ChannelRef is a destination storage channel, using its bare Telegram ID.
type ChannelRef = Peer

// ImportDialog uses signed chat IDs to distinguish users, groups and channels.
type ImportDialog struct {
	ChatID, AccessHash    int64
	Kind, Title, Username string
}

type ImportFile struct {
	ChatID, AccessHash, MessageID int64
	Filename, MIME                string
	Size, Date                    int64
}

// ErrUnsupported means a copy is unavailable and no message was sent.
var ErrUnsupported = errors.New("tg: unsupported operation")

// ImportStorage is an optional extension for user-selected source messages.
// Reads and copies must check the actual document size against the selection.
// PollBotInbox may return the same messages until the listening window closes.
type ImportStorage interface {
	ListDialogs(context.Context, AccountID, int) ([]ImportDialog, error)
	ListChatFiles(ctx context.Context, account AccountID, chatID, accessHash, offsetMsgID int64, limit int) ([]ImportFile, error)
	PollBotInbox(ctx context.Context, account AccountID, sinceUnix int64) ([]ImportFile, error)
	ReadImportFile(ctx context.Context, account AccountID, file ImportFile, dst io.Writer) error
	CopyImportFile(ctx context.Context, account AccountID, file ImportFile, target ChannelRef, caption string) (MessageRef, error)
}
