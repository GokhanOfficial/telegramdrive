// Package tgtest holds the behavioural contract every tg.Storage
// implementation must pass.
package tgtest

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// Expirer is implemented by backends that can simulate the server forgetting
// saved upload pieces. The expiry case of the contract runs only for them.
type Expirer interface {
	ExpireUploads()
}

// testSize is the document size used by the contract: three full pieces and
// a short, unaligned last piece (four pieces, under 2 MiB).
const testSize = 3*tg.PieceSize + 12345

// RunContract runs the Storage contract. newStorage is called once per
// subtest and must return a storage with no saved uploads, an account and a
// channel the account may post to.
func RunContract(t *testing.T, newStorage func(t *testing.T) (s tg.Storage, acct tg.AccountID, peer tg.Peer)) {
	t.Helper()
	ctx := context.Background()

	t.Run("OutOfOrderUploadRoundTrip", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		data := testData(1, testSize)
		id := s.NewUploadID()
		pieces := split(data)
		for _, i := range []int{3, 1, 2, 0} {
			buf := bytes.Clone(pieces[i])
			mustSave(t, s, acct, id, i, len(pieces), buf)
			clear(buf) // the caller's buffer must not alias stored bytes
		}
		m, err := s.SendDocument(ctx, acct, peer, id, len(pieces), "file.bin", "cap one")
		if err != nil {
			t.Fatalf("SendDocument: %v", err)
		}
		if m.Size != int64(len(data)) || m.FileName != "file.bin" || m.Caption != "cap one" || m.Text != "cap one" || !m.HasDocument {
			t.Fatalf("message = %+v, want size %d, file.bin, caption and text cap one, a document", m, len(data))
		}
		if m.Ref.Channel != peer.ChannelID || m.Ref.MessageID <= 0 || m.Date.IsZero() {
			t.Fatalf("message ref/date = %+v / %v, want channel %d, positive id, date set", m.Ref, m.Date, peer.ChannelID)
		}
		if got := readAll(t, s, acct, m.Ref, m.Size); !bytes.Equal(got, data) {
			t.Fatal("read-back bytes differ from uploaded bytes")
		}
		got := mustGet(t, s, acct, peer.ChannelID, m.Ref.MessageID)
		if len(got) != 1 || !sameMessage(got[0], m) {
			t.Fatalf("GetMessages = %+v, want [%+v]", got, m)
		}
	})

	t.Run("ConcurrentPieces", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		data := testData(2, testSize)
		id := s.NewUploadID()
		pieces := split(data)
		var wg sync.WaitGroup
		errs := make([]error, len(pieces))
		for i := range pieces {
			wg.Go(func() { errs[i] = s.SavePiece(ctx, acct, id, i, len(pieces), pieces[i]) })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("SavePiece: %v", err)
		}
		m, err := s.SendDocument(ctx, acct, peer, id, len(pieces), "c.bin", "")
		if err != nil {
			t.Fatalf("SendDocument: %v", err)
		}
		if got := readAll(t, s, acct, m.Ref, m.Size); !bytes.Equal(got, data) {
			t.Fatal("read-back bytes differ after concurrent upload")
		}
	})

	t.Run("ResendSamePieceIsIdempotent", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		data := testData(3, testSize)
		id := s.NewUploadID()
		pieces := split(data)
		mustSave(t, s, acct, id, 0, len(pieces), pieces[0])
		for i := range pieces {
			mustSave(t, s, acct, id, i, len(pieces), pieces[i])
		}
		m := mustSend(t, s, acct, peer, id, len(pieces))
		if m.Size != int64(len(data)) {
			t.Fatalf("Size = %d, want %d (resent piece counted twice?)", m.Size, len(data))
		}
		if got := readAll(t, s, acct, m.Ref, m.Size); !bytes.Equal(got, data) {
			t.Fatal("read-back bytes differ after resending a piece")
		}
	})

	// Resends must carry identical bytes: Telegram ignores a resent piece
	// once both pieces of its 1 MiB pair are saved, so resending different
	// bytes has an undefined outcome and is not checked.
	t.Run("ResendIdenticalPieceIsNoOp", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		data := testData(4, testSize)
		id := s.NewUploadID()
		pieces := split(data)
		for i := range pieces {
			mustSave(t, s, acct, id, i, len(pieces), pieces[i])
		}
		// Pieces 0 and 1 form a complete pair; 3 is the last piece.
		for _, i := range []int{1, 0, 3} {
			mustSave(t, s, acct, id, i, len(pieces), bytes.Clone(pieces[i]))
		}
		m := mustSend(t, s, acct, peer, id, len(pieces))
		if m.Size != int64(len(data)) {
			t.Fatalf("Size = %d, want %d", m.Size, len(data))
		}
		if got := readAll(t, s, acct, m.Ref, m.Size); !bytes.Equal(got, data) {
			t.Fatal("read-back bytes differ after resending identical pieces")
		}
	})

	t.Run("MissingPieceIsIncomplete", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		data := testData(5, testSize)
		id := s.NewUploadID()
		pieces := split(data)
		for _, i := range []int{0, 1, 3} {
			mustSave(t, s, acct, id, i, len(pieces), pieces[i])
		}
		if _, err := s.SendDocument(ctx, acct, peer, id, len(pieces), "f", ""); !errors.Is(err, tg.ErrUploadIncomplete) {
			t.Fatalf("SendDocument with piece 2 missing: err = %v, want ErrUploadIncomplete", err)
		}
		// A failed send keeps the saved pieces: completing the upload works.
		mustSave(t, s, acct, id, 2, len(pieces), pieces[2])
		m := mustSend(t, s, acct, peer, id, len(pieces))
		if got := readAll(t, s, acct, m.Ref, m.Size); !bytes.Equal(got, data) {
			t.Fatal("read-back bytes differ after completing the upload")
		}
	})

	t.Run("WrongTotalIsIncomplete", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		pieces := split(testData(6, testSize))
		id := s.NewUploadID()
		for i := range pieces {
			mustSave(t, s, acct, id, i, len(pieces), pieces[i])
		}
		if _, err := s.SendDocument(ctx, acct, peer, id, len(pieces)+1, "f", ""); !errors.Is(err, tg.ErrUploadIncomplete) {
			t.Fatalf("SendDocument with total+1: err = %v, want ErrUploadIncomplete", err)
		}
	})

	t.Run("ExpiredUpload", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		exp, ok := s.(Expirer)
		if !ok {
			t.Skip("backend cannot simulate upload expiry")
		}
		pieces := split(testData(7, testSize))
		id := s.NewUploadID()
		for i := range pieces {
			mustSave(t, s, acct, id, i, len(pieces), pieces[i])
		}
		exp.ExpireUploads()
		if _, err := s.SendDocument(ctx, acct, peer, id, len(pieces), "f", ""); !errors.Is(err, tg.ErrUploadExpired) {
			t.Fatalf("SendDocument after expiry: err = %v, want ErrUploadExpired", err)
		}
		// Uploading again under a new id works.
		id2 := s.NewUploadID()
		if id2 == id {
			t.Fatal("NewUploadID returned the expired id again")
		}
		for i := range pieces {
			mustSave(t, s, acct, id2, i, len(pieces), pieces[i])
		}
		mustSend(t, s, acct, peer, id2, len(pieces))
	})

	// The inconsistent-total case below is client-side bookkeeping: the
	// server only checks totals at send time, so a real backend must track
	// each upload's total itself. The piece limit depends on the account:
	// tg.PremiumMaxPieces for Premium users, tg.BotMaxPieces otherwise.
	t.Run("BadPieces", func(t *testing.T) {
		s, acct, _ := newStorage(t)
		full := make([]byte, tg.PieceSize)
		self, err := s.Self(ctx, acct)
		if err != nil {
			t.Fatalf("Self: %v", err)
		}
		limit := tg.BotMaxPieces
		if self.Premium {
			limit = tg.PremiumMaxPieces
		}
		cases := []struct {
			name         string
			piece, total int
			size         int
		}{
			{"negative index", -1, 3, tg.PieceSize},
			{"index equals total", 3, 3, 10},
			{"zero total", 0, 0, 10},
			{"total above premium limit", 0, tg.PremiumMaxPieces + 1, tg.PieceSize},
			{"total above the account's limit", limit, limit + 1, 1},
			{"short non-last piece", 0, 3, tg.PieceSize - 1},
			{"long non-last piece", 1, 3, tg.PieceSize + 1},
			{"empty last piece", 2, 3, 0},
			{"long last piece", 2, 3, tg.PieceSize + 1},
			{"empty single piece", 0, 1, 0},
		}
		for _, c := range cases {
			err := s.SavePiece(ctx, acct, s.NewUploadID(), c.piece, c.total, make([]byte, c.size))
			if !errors.Is(err, tg.ErrBadPiece) {
				t.Errorf("%s: err = %v, want ErrBadPiece", c.name, err)
			}
		}
		// Boundaries that are valid.
		mustSave(t, s, acct, s.NewUploadID(), limit-1, limit, []byte{1})
		mustSave(t, s, acct, s.NewUploadID(), 0, 1, full)
		mustSave(t, s, acct, s.NewUploadID(), 0, 1, []byte{1})
		// The total must stay consistent across the pieces of one upload.
		id := s.NewUploadID()
		mustSave(t, s, acct, id, 0, 3, full)
		if err := s.SavePiece(ctx, acct, id, 1, 4, full); !errors.Is(err, tg.ErrBadPiece) {
			t.Errorf("inconsistent total: err = %v, want ErrBadPiece", err)
		}
	})

	t.Run("EditCaption", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		m := uploadDoc(t, s, acct, peer, testData(8, 1000), "e.bin", "old")
		if err := s.EditCaption(ctx, acct, m.Ref, "new caption"); err != nil {
			t.Fatalf("EditCaption: %v", err)
		}
		got := mustGet(t, s, acct, peer.ChannelID, m.Ref.MessageID)
		want := m
		want.Caption = "new caption"
		want.Text = "new caption"
		if len(got) != 1 || !sameMessage(got[0], want) {
			t.Fatalf("GetMessages = %+v, want [%+v]", got, want)
		}
		missing := tg.MessageRef{Channel: peer.ChannelID, MessageID: m.Ref.MessageID + 1000}
		if err := s.EditCaption(ctx, acct, missing, "x"); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("EditCaption on missing message: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("CopyDocument", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		data := testData(9, testSize)
		orig := uploadDoc(t, s, acct, peer, data, "orig.bin", "orig caption")
		cp, err := s.CopyDocument(ctx, acct, orig.Ref, peer, "copy caption")
		if err != nil {
			t.Fatalf("CopyDocument: %v", err)
		}
		if cp.Ref.MessageID == orig.Ref.MessageID || cp.Ref.Channel != peer.ChannelID {
			t.Fatalf("copy ref = %+v, want a new message in channel %d (orig %+v)", cp.Ref, peer.ChannelID, orig.Ref)
		}
		if cp.Size != orig.Size || cp.Caption != "copy caption" {
			t.Fatalf("copy = %+v, want size %d and caption %q", cp, orig.Size, "copy caption")
		}
		if cp.FileName != orig.FileName {
			t.Fatalf("copy FileName = %q, want the source's %q", cp.FileName, orig.FileName)
		}
		got := mustGet(t, s, acct, peer.ChannelID, orig.Ref.MessageID, cp.Ref.MessageID)
		if len(got) != 2 || got[0].Caption != "orig caption" || got[1].Caption != "copy caption" {
			t.Fatalf("GetMessages = %+v, want original and copy with own captions", got)
		}
		if err := s.DeleteMessages(ctx, acct, peer.ChannelID, []int{orig.Ref.MessageID}); err != nil {
			t.Fatalf("DeleteMessages: %v", err)
		}
		if got := readAll(t, s, acct, cp.Ref, cp.Size); !bytes.Equal(got, data) {
			t.Fatal("copy unreadable or different after deleting the original")
		}
		if _, err := s.CopyDocument(ctx, acct, orig.Ref, peer, ""); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("CopyDocument of deleted message: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("DeleteMessages", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		a := uploadDoc(t, s, acct, peer, testData(10, 5000), "a", "")
		b := uploadDoc(t, s, acct, peer, testData(11, 5000), "b", "")
		missingID := b.Ref.MessageID + 1000
		if err := s.DeleteMessages(ctx, acct, peer.ChannelID, []int{a.Ref.MessageID, missingID}); err != nil {
			t.Fatalf("DeleteMessages(existing, missing): %v", err)
		}
		got := mustGet(t, s, acct, peer.ChannelID, a.Ref.MessageID, b.Ref.MessageID)
		if len(got) != 1 || got[0].Ref != b.Ref {
			t.Fatalf("GetMessages after delete = %+v, want only %+v", got, b.Ref)
		}
		if _, err := s.ReadRange(ctx, acct, a.Ref, 0, tg.MaxReadLimit); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("ReadRange of deleted message: err = %v, want ErrNotFound", err)
		}
		if err := s.EditCaption(ctx, acct, a.Ref, "x"); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("EditCaption of deleted message: err = %v, want ErrNotFound", err)
		}
		if err := s.DeleteMessages(ctx, acct, peer.ChannelID, []int{a.Ref.MessageID}); err != nil {
			t.Fatalf("deleting an already deleted message: %v", err)
		}
		ids := make([]int, tg.MaxDeleteIDs+1)
		for i := range ids {
			ids[i] = missingID + 1 + i
		}
		if err := s.DeleteMessages(ctx, acct, peer.ChannelID, ids[:tg.MaxDeleteIDs]); err != nil {
			t.Fatalf("DeleteMessages with %d ids: %v", tg.MaxDeleteIDs, err)
		}
		if err := s.DeleteMessages(ctx, acct, peer.ChannelID, append(ids, b.Ref.MessageID)); !errors.Is(err, tg.ErrTooManyIDs) {
			t.Fatalf("DeleteMessages with %d ids: err = %v, want ErrTooManyIDs", len(ids)+1, err)
		}
		if got := mustGet(t, s, acct, peer.ChannelID, b.Ref.MessageID); len(got) != 1 {
			t.Fatal("a rejected oversized delete still deleted messages")
		}
	})

	t.Run("GetMessagesOrderAndIDs", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		a := uploadDoc(t, s, acct, peer, testData(12, 100), "a", "ca")
		b := uploadDoc(t, s, acct, peer, testData(13, 200), "b", "cb")
		if b.Ref.MessageID <= a.Ref.MessageID {
			t.Fatalf("message ids not increasing: %d then %d", a.Ref.MessageID, b.Ref.MessageID)
		}
		got := mustGet(t, s, acct, peer.ChannelID, b.Ref.MessageID, b.Ref.MessageID+1000, a.Ref.MessageID)
		if len(got) != 2 || !sameMessage(got[0], b) || !sameMessage(got[1], a) {
			t.Fatalf("GetMessages = %+v, want [%+v %+v]", got, b, a)
		}
		if got := mustGet(t, s, acct, peer.ChannelID); len(got) != 0 {
			t.Fatalf("GetMessages() = %+v, want none", got)
		}
	})

	t.Run("ReadRangeRules", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		data := testData(14, testSize)
		m := uploadDoc(t, s, acct, peer, data, "r", "")
		bad := []struct {
			name   string
			offset int64
			limit  int
		}{
			{"unaligned offset", 4095, 4096},
			{"negative offset", -4096, 4096},
			{"zero limit", 0, 0},
			{"unaligned limit", 0, 4095},
			{"limit not dividing 1 MiB", 0, 3 * 4096},
			{"limit above 1 MiB", 0, 2 * tg.MaxReadLimit},
			{"window crossing 1 MiB", tg.MaxReadLimit - 4096, 8192},
			{"1 MiB window at half offset", tg.MaxReadLimit / 2, tg.MaxReadLimit},
		}
		for _, c := range bad {
			if _, err := s.ReadRange(ctx, acct, m.Ref, c.offset, c.limit); !errors.Is(err, tg.ErrBadRange) {
				t.Errorf("%s (offset %d, limit %d): err = %v, want ErrBadRange", c.name, c.offset, c.limit, err)
			}
		}
		good := []struct {
			offset int64
			limit  int
		}{
			{4096, 4096},
			{tg.MaxReadLimit / 2, tg.MaxReadLimit / 2},
			{tg.MaxReadLimit - 4096, 4096},
			{0, tg.MaxReadLimit},
		}
		for _, c := range good {
			got, err := s.ReadRange(ctx, acct, m.Ref, c.offset, c.limit)
			if err != nil {
				t.Fatalf("ReadRange(%d, %d): %v", c.offset, c.limit, err)
			}
			if want := data[c.offset : c.offset+int64(c.limit)]; !bytes.Equal(got, want) {
				t.Fatalf("ReadRange(%d, %d) returned wrong bytes", c.offset, c.limit)
			}
		}
		// The last window is short at EOF.
		got, err := s.ReadRange(ctx, acct, m.Ref, tg.MaxReadLimit, tg.MaxReadLimit)
		if err != nil {
			t.Fatalf("ReadRange at last window: %v", err)
		}
		if want := data[tg.MaxReadLimit:]; len(got) != len(want) || !bytes.Equal(got, want) {
			t.Fatalf("last window: got %d bytes, want %d matching bytes", len(got), len(want))
		}
		clear(got) // mutating a returned slice must not change the document
		got, err = s.ReadRange(ctx, acct, m.Ref, 2*tg.MaxReadLimit, tg.MaxReadLimit)
		if err != nil || len(got) != 0 {
			t.Fatalf("ReadRange past EOF = %d bytes, %v; want 0 bytes, nil", len(got), err)
		}
		if got := readAll(t, s, acct, m.Ref, m.Size); !bytes.Equal(got, data) {
			t.Fatal("document changed after mutating a returned slice")
		}
		missing := tg.MessageRef{Channel: peer.ChannelID, MessageID: m.Ref.MessageID + 1000}
		if _, err := s.ReadRange(ctx, acct, missing, 0, tg.MaxReadLimit); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("ReadRange of missing message: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("TextMessages", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		m, err := s.SendText(ctx, acct, peer, "vault v1")
		if err != nil {
			t.Fatalf("SendText: %v", err)
		}
		if m.Ref.Channel != peer.ChannelID || m.Ref.MessageID <= 0 || m.Date.IsZero() {
			t.Fatalf("text message ref/date = %+v / %v, want channel %d, positive id, date set", m.Ref, m.Date, peer.ChannelID)
		}
		if m.Text != "vault v1" || m.HasDocument || m.Caption != "" || m.FileName != "" || m.Size != 0 {
			t.Fatalf("text message = %+v, want Text %q, no document, no caption/file/size", m, "vault v1")
		}
		if got := mustGet(t, s, acct, peer.ChannelID, m.Ref.MessageID); len(got) != 1 || !sameMessage(got[0], m) {
			t.Fatalf("GetMessages = %+v, want [%+v]", got, m)
		}
		if err := s.EditText(ctx, acct, m.Ref, "vault v2"); err != nil {
			t.Fatalf("EditText: %v", err)
		}
		// Editing to the current text is not an error (MESSAGE_NOT_MODIFIED).
		if err := s.EditText(ctx, acct, m.Ref, "vault v2"); err != nil {
			t.Fatalf("EditText to the same text: %v", err)
		}
		want := m
		want.Text = "vault v2"
		if got := mustGet(t, s, acct, peer.ChannelID, m.Ref.MessageID); len(got) != 1 || !sameMessage(got[0], want) {
			t.Fatalf("GetMessages after EditText = %+v, want [%+v]", got, want)
		}
		missing := tg.MessageRef{Channel: peer.ChannelID, MessageID: m.Ref.MessageID + 1000}
		if err := s.EditText(ctx, acct, missing, "x"); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("EditText on missing message: err = %v, want ErrNotFound", err)
		}

		// Documents and text messages share the channel's id sequence; a
		// document's Text is its caption.
		d := uploadDoc(t, s, acct, peer, testData(16, 100), "d.bin", "doc caption")
		if d.Ref.MessageID <= m.Ref.MessageID {
			t.Fatalf("document id %d not after text id %d", d.Ref.MessageID, m.Ref.MessageID)
		}
		if !d.HasDocument || d.Text != "doc caption" || d.Caption != "doc caption" {
			t.Fatalf("document message = %+v, want HasDocument and Text == Caption == %q", d, "doc caption")
		}
		if err := s.EditCaption(ctx, acct, d.Ref, "new caption"); err != nil {
			t.Fatalf("EditCaption: %v", err)
		}
		got := mustGet(t, s, acct, peer.ChannelID, m.Ref.MessageID, d.Ref.MessageID)
		if len(got) != 2 || got[0].HasDocument || !got[1].HasDocument || got[1].Text != "new caption" || got[1].Caption != "new caption" {
			t.Fatalf("GetMessages = %+v, want the text message then the document with Text == Caption == %q", got, "new caption")
		}
	})

	t.Run("Pin", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		m, err := s.SendText(ctx, acct, peer, "pin me")
		if err != nil {
			t.Fatalf("SendText: %v", err)
		}
		if err := s.Pin(ctx, acct, m.Ref); err != nil {
			t.Fatalf("Pin: %v", err)
		}
		missing := tg.MessageRef{Channel: peer.ChannelID, MessageID: m.Ref.MessageID + 1000}
		if err := s.Pin(ctx, acct, missing); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("Pin of missing message: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("Self", func(t *testing.T) {
		s, acct, _ := newStorage(t)
		info, err := s.Self(ctx, acct)
		if err != nil {
			t.Fatalf("Self: %v", err)
		}
		if info.ID == 0 {
			t.Fatalf("Self = %+v, want a non-zero user id", info)
		}
	})

	t.Run("CanceledContext", func(t *testing.T) {
		s, acct, peer := newStorage(t)
		m := uploadDoc(t, s, acct, peer, testData(15, 100), "x", "")
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.SavePiece(cctx, acct, s.NewUploadID(), 0, 1, []byte{1}); !errors.Is(err, context.Canceled) {
			t.Errorf("SavePiece: err = %v, want context.Canceled", err)
		}
		if _, err := s.ReadRange(cctx, acct, m.Ref, 0, tg.MaxReadLimit); !errors.Is(err, context.Canceled) {
			t.Errorf("ReadRange: err = %v, want context.Canceled", err)
		}
		if err := s.EditCaption(cctx, acct, m.Ref, "changed"); !errors.Is(err, context.Canceled) {
			t.Errorf("EditCaption: err = %v, want context.Canceled", err)
		}
		if got := mustGet(t, s, acct, peer.ChannelID, m.Ref.MessageID); len(got) != 1 || got[0].Caption != "" {
			t.Errorf("canceled EditCaption changed the message: %+v", got)
		}
		if _, err := s.SendText(cctx, acct, peer, "x"); !errors.Is(err, context.Canceled) {
			t.Errorf("SendText: err = %v, want context.Canceled", err)
		}
		if got := mustGet(t, s, acct, peer.ChannelID, m.Ref.MessageID+1); len(got) != 0 {
			t.Errorf("canceled SendText posted a message: %+v", got)
		}
	})
}

// testData returns n deterministic pseudo-random bytes.
func testData(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// split cuts data into upload pieces.
func split(data []byte) [][]byte {
	var out [][]byte
	for len(data) > tg.PieceSize {
		out = append(out, data[:tg.PieceSize])
		data = data[tg.PieceSize:]
	}
	return append(out, data)
}

func mustSave(t *testing.T, s tg.Storage, acct tg.AccountID, id int64, piece, total int, data []byte) {
	t.Helper()
	if err := s.SavePiece(context.Background(), acct, id, piece, total, data); err != nil {
		t.Fatalf("SavePiece(%d/%d, %d bytes): %v", piece, total, len(data), err)
	}
}

func mustSend(t *testing.T, s tg.Storage, acct tg.AccountID, peer tg.Peer, id int64, total int) tg.Message {
	t.Helper()
	m, err := s.SendDocument(context.Background(), acct, peer, id, total, "f.bin", "")
	if err != nil {
		t.Fatalf("SendDocument: %v", err)
	}
	return m
}

func mustGet(t *testing.T, s tg.Storage, acct tg.AccountID, channel int64, ids ...int) []tg.Message {
	t.Helper()
	got, err := s.GetMessages(context.Background(), acct, channel, ids)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	return got
}

// uploadDoc uploads data in order and sends it as a document.
func uploadDoc(t *testing.T, s tg.Storage, acct tg.AccountID, peer tg.Peer, data []byte, name, caption string) tg.Message {
	t.Helper()
	id := s.NewUploadID()
	pieces := split(data)
	for i := range pieces {
		mustSave(t, s, acct, id, i, len(pieces), pieces[i])
	}
	m, err := s.SendDocument(context.Background(), acct, peer, id, len(pieces), name, caption)
	if err != nil {
		t.Fatalf("SendDocument: %v", err)
	}
	return m
}

// readAll reads a document of the given size in 1 MiB windows.
func readAll(t *testing.T, s tg.Storage, acct tg.AccountID, ref tg.MessageRef, size int64) []byte {
	t.Helper()
	var out []byte
	for off := int64(0); off < size; off += tg.MaxReadLimit {
		b, err := s.ReadRange(context.Background(), acct, ref, off, tg.MaxReadLimit)
		if err != nil {
			t.Fatalf("ReadRange(%d): %v", off, err)
		}
		if want := min(size-off, tg.MaxReadLimit); int64(len(b)) != want {
			t.Fatalf("ReadRange(%d) returned %d bytes, want %d", off, len(b), want)
		}
		out = append(out, b...)
	}
	return out
}

// sameMessage compares messages, allowing for monotonic clock readings and
// time zones in Date.
func sameMessage(a, b tg.Message) bool {
	return a.Ref == b.Ref && a.FileName == b.FileName && a.Size == b.Size &&
		a.Caption == b.Caption && a.Text == b.Text && a.HasDocument == b.HasDocument &&
		a.Date.Equal(b.Date)
}
