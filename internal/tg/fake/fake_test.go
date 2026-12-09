package fake_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/tgtest"
)

const (
	acct = tg.AccountID(7)
	chat = int64(1001)
)

var peer = tg.Peer{ChannelID: chat}

func TestContract(t *testing.T) {
	tgtest.RunContract(t, func(t *testing.T) (tg.Storage, tg.AccountID, tg.Peer) {
		return fake.New(fake.Options{}), acct, peer
	})
}

// A Premium account may upload up to tg.PremiumMaxPieces pieces.
func TestContractPremium(t *testing.T) {
	tgtest.RunContract(t, func(t *testing.T) (tg.Storage, tg.AccountID, tg.Peer) {
		return fake.New(fake.Options{Self: map[tg.AccountID]tg.SelfInfo{acct: {ID: 70, Premium: true}}}), acct, peer
	})
}

// The contract also runs in directory mode, which has its own upload and
// read paths.
func TestContractDirectory(t *testing.T) {
	tgtest.RunContract(t, func(t *testing.T) (tg.Storage, tg.AccountID, tg.Peer) {
		return fake.New(fake.Options{Dir: t.TempDir()}), acct, peer
	})
}

// sendSmall uploads a one-piece document.
func sendSmall(t *testing.T, s *fake.Storage, a tg.AccountID, data []byte, caption string) tg.Message {
	t.Helper()
	ctx := context.Background()
	id := s.NewUploadID()
	if err := s.SavePiece(ctx, a, id, 0, 1, data); err != nil {
		t.Fatalf("SavePiece: %v", err)
	}
	m, err := s.SendDocument(ctx, a, peer, id, 1, "small.bin", caption)
	if err != nil {
		t.Fatalf("SendDocument: %v", err)
	}
	return m
}

func TestFailNextInjectsFloodWait(t *testing.T) {
	ctx := context.Background()
	s := fake.New(fake.Options{})
	id := s.NewUploadID()
	if err := s.SavePiece(ctx, acct, id, 0, 1, []byte("hello")); err != nil {
		t.Fatalf("SavePiece: %v", err)
	}
	s.FailNext("SendDocument", tg.FloodWait{Seconds: 38})

	_, err := s.SendDocument(ctx, acct, peer, id, 1, "f", "")
	var fw tg.FloodWait
	if !errors.As(err, &fw) || fw.Seconds != 38 {
		t.Fatalf("err = %v, want FloodWait{38}", err)
	}
	// One-shot: the retry succeeds, and the injected failure did not consume
	// the upload.
	m, err := s.SendDocument(ctx, acct, peer, id, 1, "f", "")
	if err != nil {
		t.Fatalf("retry after injected failure: %v", err)
	}
	if got, err := s.ReadRange(ctx, acct, m.Ref, 0, tg.MaxReadLimit); err != nil || string(got) != "hello" {
		t.Fatalf("ReadRange = %q, %v; want hello", got, err)
	}
}

func TestFailNextOnlyAffectsNamedOp(t *testing.T) {
	ctx := context.Background()
	s := fake.New(fake.Options{})
	m := sendSmall(t, s, acct, []byte("x"), "c")
	injected := errors.New("boom")
	s.FailNext("EditCaption", injected)
	if _, err := s.GetMessages(ctx, acct, chat, []int{m.Ref.MessageID}); err != nil {
		t.Fatalf("GetMessages consumed EditCaption's failure: %v", err)
	}
	if err := s.EditCaption(ctx, acct, m.Ref, "new"); !errors.Is(err, injected) {
		t.Fatalf("EditCaption err = %v, want injected", err)
	}
	got, _ := s.GetMessages(ctx, acct, chat, []int{m.Ref.MessageID})
	if len(got) != 1 || got[0].Caption != "c" {
		t.Fatalf("failed EditCaption changed state: %+v", got)
	}
}

func TestFailNextUnknownOpPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("FailNext with a misspelled op did not panic")
		}
	}()
	fake.New(fake.Options{}).FailNext("SendDocuments", errors.New("x"))
}

func TestLatencyHonorsContext(t *testing.T) {
	s := fake.New(fake.Options{Latency: time.Hour})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.GetMessages(ctx, acct, chat, []int{1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("call took %v, latency ignored the context", d)
	}
}

func TestLatencyDelaysCalls(t *testing.T) {
	const lat = 30 * time.Millisecond
	s := fake.New(fake.Options{Latency: lat})
	start := time.Now()
	if _, err := s.GetMessages(context.Background(), acct, chat, nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < lat {
		t.Fatalf("call took %v, want at least %v", d, lat)
	}
}

func TestStats(t *testing.T) {
	ctx := context.Background()
	s := fake.New(fake.Options{})
	other := tg.AccountID(8)
	m := sendSmall(t, s, acct, bytes.Repeat([]byte{1}, 5000), "")
	sendSmall(t, s, other, []byte{2, 3}, "")
	if _, err := s.ReadRange(ctx, other, m.Ref, 0, 4096); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePiece(ctx, acct, s.NewUploadID(), 0, 2, []byte{1}); !errors.Is(err, tg.ErrBadPiece) {
		t.Fatalf("bad piece accepted: %v", err)
	}

	st := s.Stats()
	if st.Calls["SavePiece"] != 3 || st.Calls["SendDocument"] != 2 || st.Calls["ReadRange"] != 1 {
		t.Fatalf("Calls = %v, want SavePiece 3, SendDocument 2, ReadRange 1", st.Calls)
	}
	if st.Uploaded[acct] != 5000 || st.Uploaded[other] != 2 {
		t.Fatalf("Uploaded = %v, want %d:5000 %d:2 (rejected pieces not counted)", st.Uploaded, acct, other)
	}
	if st.Downloaded[other] != 4096 || st.Downloaded[acct] != 0 {
		t.Fatalf("Downloaded = %v, want %d:4096", st.Downloaded, other)
	}
	// Stats is a snapshot.
	st.Calls["SavePiece"] = 100
	if s.Stats().Calls["SavePiece"] != 3 {
		t.Fatal("mutating a Stats snapshot changed the fake")
	}
}

func TestUploadsBelongToTheirAccount(t *testing.T) {
	ctx := context.Background()
	s := fake.New(fake.Options{})
	id := s.NewUploadID()
	if err := s.SavePiece(ctx, acct, id, 0, 1, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendDocument(ctx, tg.AccountID(8), peer, id, 1, "f", ""); !errors.Is(err, tg.ErrUploadIncomplete) {
		t.Fatalf("another account sent the upload: err = %v, want ErrUploadIncomplete", err)
	}
}

func TestDirectoryModePersists(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	data := bytes.Repeat([]byte("0123456789"), tg.PieceSize/10+7) // two pieces
	id := s.NewUploadID()
	if err := s.SavePiece(ctx, acct, id, 1, 2, data[tg.PieceSize:]); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePiece(ctx, acct, id, 0, 2, data[:tg.PieceSize]); err != nil {
		t.Fatal(err)
	}
	m, err := s.SendDocument(ctx, acct, peer, id, 2, "d.bin", "persisted")
	if err != nil {
		t.Fatal(err)
	}
	gone := sendSmall(t, s, acct, []byte("delete me"), "")
	if err := s.DeleteMessages(ctx, acct, chat, []int{gone.Ref.MessageID}); err != nil {
		t.Fatal(err)
	}

	r := fake.New(fake.Options{Dir: dir})
	got, err := r.GetMessages(ctx, acct, chat, []int{m.Ref.MessageID, gone.Ref.MessageID})
	if err != nil || len(got) != 1 || got[0].Caption != "persisted" || got[0].Size != int64(len(data)) || got[0].FileName != "d.bin" {
		t.Fatalf("reopened GetMessages = %+v, %v; want the sent message only", got, err)
	}
	read, err := r.ReadRange(ctx, acct, m.Ref, 0, tg.MaxReadLimit)
	if err != nil || !bytes.Equal(read, data) {
		t.Fatalf("reopened ReadRange: %d bytes, %v; want the uploaded %d bytes", len(read), err, len(data))
	}
	// Message ids keep increasing after reopening.
	next := sendSmall(t, r, acct, []byte("n"), "")
	if next.Ref.MessageID <= gone.Ref.MessageID {
		t.Fatalf("message id %d reused after reopen (last was %d)", next.Ref.MessageID, gone.Ref.MessageID)
	}
}

// dirFiles returns the regular files in dir/sub with their contents.
func dirFiles(t *testing.T, dir, sub string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, sub))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, sub, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = b
	}
	return out
}

// onlyFile returns the contents of the single file in dir/sub.
func onlyFile(t *testing.T, dir, sub string) []byte {
	t.Helper()
	files := dirFiles(t, dir, sub)
	if len(files) != 1 {
		t.Fatalf("%s holds %d files, want 1", sub, len(files))
	}
	for _, b := range files {
		return b
	}
	return nil
}

func TestDirectoryModeSpillsPiecesToDisk(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	data := bytes.Repeat([]byte("abcdefg"), (2*tg.PieceSize+999)/7)
	id := s.NewUploadID()
	// Last piece first; resends with other bytes (shorter, longer) are
	// rejected without touching the part file, an identical one is a no-op.
	last := data[2*tg.PieceSize:]
	if err := s.SavePiece(ctx, acct, id, 2, 3, last); err != nil {
		t.Fatal(err)
	}
	for _, p := range [][]byte{last[:10], bytes.Repeat([]byte{9}, len(last)+5)} {
		if err := s.SavePiece(ctx, acct, id, 2, 3, p); !errors.Is(err, tg.ErrPieceMismatch) {
			t.Fatalf("resend of %d other bytes: %v, want ErrPieceMismatch", len(p), err)
		}
	}
	if err := s.SavePiece(ctx, acct, id, 2, 3, bytes.Clone(last)); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{1, 0} {
		if err := s.SavePiece(ctx, acct, id, i, 3, data[i*tg.PieceSize:(i+1)*tg.PieceSize]); err != nil {
			t.Fatal(err)
		}
	}
	parts := dirFiles(t, dir, "uploads")
	if len(parts) != 2 {
		t.Fatalf("uploads holds %v, want a part file and its index", keys(parts))
	}
	if got := parts[fmt.Sprintf("%d-%d.part", acct, id)]; !bytes.Equal(got, data) {
		t.Fatalf("part file has %d bytes, want the %d uploaded bytes in place", len(got), len(data))
	}
	if docs := dirFiles(t, dir, "docs"); len(docs) != 0 {
		t.Fatalf("docs holds %d files before SendDocument", len(docs))
	}

	m, err := s.SendDocument(ctx, acct, peer, id, 3, "spill.bin", "")
	if err != nil {
		t.Fatal(err)
	}
	if m.Size != int64(len(data)) {
		t.Fatalf("Size = %d, want %d", m.Size, len(data))
	}
	if up := dirFiles(t, dir, "uploads"); len(up) != 0 {
		t.Fatalf("uploads still holds %d files after SendDocument", len(up))
	}
	if got := onlyFile(t, dir, "docs"); !bytes.Equal(got, data) {
		t.Fatalf("document file has %d bytes, want the %d uploaded bytes", len(got), len(data))
	}
}

func TestDirectoryModeRejectsShorterLastPieceResend(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	id := s.NewUploadID()
	if err := s.SavePiece(ctx, acct, id, 0, 1, []byte("longer piece")); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePiece(ctx, acct, id, 0, 1, []byte("short")); !errors.Is(err, tg.ErrPieceMismatch) {
		t.Fatalf("shorter resend: %v, want ErrPieceMismatch", err)
	}
	m, err := s.SendDocument(ctx, acct, peer, id, 1, "f", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadRange(ctx, acct, m.Ref, 0, tg.MaxReadLimit)
	if err != nil || string(got) != "longer piece" || m.Size != 12 {
		t.Fatalf("read %q (size %d), %v; want the first bytes %q", got, m.Size, err, "longer piece")
	}
}

func TestDirModeKeepsPartialUploadsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	data := bytes.Repeat([]byte("xyz"), (2*tg.PieceSize+777)/3)
	pieces := [][]byte{data[:tg.PieceSize], data[tg.PieceSize : 2*tg.PieceSize], data[2*tg.PieceSize:]}
	id := s.NewUploadID()
	for _, i := range []int{2, 0} {
		if err := s.SavePiece(ctx, acct, id, i, 3, pieces[i]); err != nil {
			t.Fatal(err)
		}
	}

	r := fake.New(fake.Options{Dir: dir})
	// The restored upload still knows its total.
	if err := r.SavePiece(ctx, acct, id, 1, 4, pieces[1]); !errors.Is(err, tg.ErrBadPiece) {
		t.Fatalf("inconsistent total after restart: err = %v, want ErrBadPiece", err)
	}
	if _, err := r.SendDocument(ctx, acct, peer, id, 3, "f", ""); !errors.Is(err, tg.ErrUploadIncomplete) {
		t.Fatalf("send with piece 1 missing: err = %v, want ErrUploadIncomplete", err)
	}
	if err := r.SavePiece(ctx, acct, id, 1, 3, pieces[1]); err != nil {
		t.Fatal(err)
	}
	m, err := r.SendDocument(ctx, acct, peer, id, 3, "kept.bin", "")
	if err != nil {
		t.Fatalf("SendDocument after restart: %v", err)
	}
	if m.Size != int64(len(data)) {
		t.Fatalf("Size = %d, want %d", m.Size, len(data))
	}
	if got := readAllFake(t, r, m); !bytes.Equal(got, data) {
		t.Fatal("document assembled across a restart differs from the uploaded bytes")
	}
	if up := dirFiles(t, dir, "uploads"); len(up) != 0 {
		t.Fatalf("uploads holds %v after SendDocument, want nothing", keys(up))
	}
}

func TestDirModeRestartCleansUploadLeftovers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	id := s.NewUploadID()
	if err := s.SavePiece(ctx, acct, id, 0, 2, make([]byte, tg.PieceSize)); err != nil {
		t.Fatal(err)
	}
	up := filepath.Join(dir, "uploads")
	// A crashed index write and a part file whose index was never written.
	for name, b := range map[string][]byte{"7-1.json.tmp": []byte("{"), "7-2.part": {1, 2, 3}} {
		if err := os.WriteFile(filepath.Join(up, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := keys(dirFiles(t, dir, "uploads"))

	r := fake.New(fake.Options{Dir: dir})
	if _, err := r.GetMessages(ctx, acct, chat, nil); err != nil {
		t.Fatalf("New over leftovers failed: %v", err)
	}
	after := dirFiles(t, dir, "uploads")
	if len(after) != 2 || after["7-1.json.tmp"] != nil || after["7-2.part"] != nil {
		t.Fatalf("uploads holds %v (before restart %v), want only the live upload's part and index", keys(after), before)
	}
}

func TestDirModeCorruptUploadIndexFailsSetup(t *testing.T) {
	dir := t.TempDir()
	fake.New(fake.Options{Dir: dir}) // creates the layout
	if err := os.WriteFile(filepath.Join(dir, "uploads", "7-1.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := fake.New(fake.Options{Dir: dir})
	if _, err := r.GetMessages(context.Background(), acct, chat, nil); err == nil {
		t.Fatal("New accepted a corrupt upload index")
	}
}

func TestDirModeExpireUploadsRemovesFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	id := s.NewUploadID()
	if err := s.SavePiece(ctx, acct, id, 0, 2, make([]byte, tg.PieceSize)); err != nil {
		t.Fatal(err)
	}
	if up := dirFiles(t, dir, "uploads"); len(up) != 2 {
		t.Fatalf("uploads holds %v, want a part file and its index", keys(up))
	}
	s.ExpireUploads()
	if up := dirFiles(t, dir, "uploads"); len(up) != 0 {
		t.Fatalf("ExpireUploads kept %v", keys(up))
	}
	// Expired uploads stay forgotten after a restart.
	r := fake.New(fake.Options{Dir: dir})
	if err := r.SavePiece(ctx, acct, id, 1, 2, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SendDocument(ctx, acct, peer, id, 2, "f", ""); !errors.Is(err, tg.ErrUploadIncomplete) {
		t.Fatalf("send after expiry and restart: err = %v, want ErrUploadIncomplete", err)
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func readAllFake(t *testing.T, s *fake.Storage, m tg.Message) []byte {
	t.Helper()
	var out []byte
	for off := int64(0); off < m.Size; off += tg.MaxReadLimit {
		b, err := s.ReadRange(context.Background(), acct, m.Ref, off, tg.MaxReadLimit)
		if err != nil {
			t.Fatalf("ReadRange(%d): %v", off, err)
		}
		out = append(out, b...)
	}
	return out
}

func TestSelf(t *testing.T) {
	ctx := context.Background()
	user := tg.AccountID(9)
	s := fake.New(fake.Options{Self: map[tg.AccountID]tg.SelfInfo{
		user: {ID: 555, Username: "owner", Premium: true},
	}})
	if got, err := s.Self(ctx, acct); err != nil || got != (tg.SelfInfo{ID: int64(acct), Bot: true}) {
		t.Fatalf("default Self = %+v, %v; want a bot with the account's id", got, err)
	}
	if got, err := s.Self(ctx, user); err != nil || got != (tg.SelfInfo{ID: 555, Username: "owner", Premium: true}) {
		t.Fatalf("configured Self = %+v, %v; want the configured user", got, err)
	}
	s.FailNext("Self", tg.ErrAuthRevoked)
	if _, err := s.Self(ctx, user); !errors.Is(err, tg.ErrAuthRevoked) {
		t.Fatalf("injected failure: err = %v, want ErrAuthRevoked", err)
	}
}

func TestCreateChannelAndAdmins(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	user := tg.AccountID(9)
	opts := fake.Options{Dir: dir, Self: map[tg.AccountID]tg.SelfInfo{user: {ID: 555}}}
	s := fake.New(opts)
	sendSmall(t, s, acct, []byte("x"), "") // makes channel `chat` exist implicitly

	if _, err := s.CreateChannel(ctx, acct, "Drive", "about"); !errors.Is(err, tg.ErrForbidden) {
		t.Fatalf("bot CreateChannel: err = %v, want ErrForbidden", err)
	}
	a, err := s.CreateChannel(ctx, user, "Drive 1", "storage")
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	b, err := s.CreateChannel(ctx, user, "Drive 2", "")
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	if a.ChannelID <= 0 || a == b || a.ChannelID == chat || b.ChannelID == chat {
		t.Fatalf("created channels %d and %d, want distinct new positive ids (existing %d)", a.ChannelID, b.ChannelID, chat)
	}
	for range 2 { // adding the same admin twice records it once
		if err := s.AddAdmin(ctx, user, a, "drive_bot"); err != nil {
			t.Fatalf("AddAdmin: %v", err)
		}
	}

	r := fake.New(opts)
	info, ok := r.Channel(a.ChannelID)
	if !ok || info.Title != "Drive 1" || info.About != "storage" || len(info.Admins) != 1 || info.Admins[0] != "drive_bot" {
		t.Fatalf("reopened Channel(%d) = %+v, %v; want title, about and one admin", a.ChannelID, info, ok)
	}
	c, err := r.CreateChannel(ctx, user, "Drive 3", "")
	if err != nil {
		t.Fatal(err)
	}
	if c == a || c == b {
		t.Fatalf("channel id %d reused after reopen", c.ChannelID)
	}
	if m, err := r.SendText(ctx, acct, c, "first"); err != nil || m.Ref.Channel != c.ChannelID {
		t.Fatalf("SendText into a created channel = %+v, %v", m, err)
	}
}

func TestPinRecordsAndPersists(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	m, err := s.SendText(ctx, acct, peer, "vault")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Pin(ctx, acct, m.Ref); err != nil {
		t.Fatal(err)
	}
	if got := fake.New(fake.Options{Dir: dir}).Pinned(chat); got != m.Ref.MessageID {
		t.Fatalf("reopened Pinned = %d, want %d", got, m.Ref.MessageID)
	}
	if err := s.DeleteMessages(ctx, acct, chat, []int{m.Ref.MessageID}); err != nil {
		t.Fatal(err)
	}
	if got := s.Pinned(chat); got != 0 {
		t.Fatalf("Pinned = %d after deleting the pinned message, want 0", got)
	}
}

func TestTextMessagesHaveNoDocument(t *testing.T) {
	ctx := context.Background()
	for _, dir := range []string{"", t.TempDir()} {
		s := fake.New(fake.Options{Dir: dir})
		doc := sendSmall(t, s, acct, []byte("doc"), "")
		txt, err := s.SendText(ctx, acct, peer, "text")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReadRange(ctx, acct, txt.Ref, 0, tg.MaxReadLimit); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("dir %q: ReadRange of a text message: err = %v, want ErrNotFound", dir, err)
		}
		if _, err := s.CopyDocument(ctx, acct, txt.Ref, peer, ""); !errors.Is(err, tg.ErrNotFound) {
			t.Fatalf("dir %q: CopyDocument of a text message: err = %v, want ErrNotFound", dir, err)
		}
		// Deleting a text message leaves documents alone.
		if err := s.DeleteMessages(ctx, acct, chat, []int{txt.Ref.MessageID}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.ReadRange(ctx, acct, doc.Ref, 0, tg.MaxReadLimit); err != nil || string(got) != "doc" {
			t.Fatalf("dir %q: document after deleting a text message = %q, %v", dir, got, err)
		}
	}
}

func TestDirectoryModeDeleteRemovesUnsharedDocs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := fake.New(fake.Options{Dir: dir})
	m := sendSmall(t, s, acct, []byte("doc"), "")
	cp, err := s.CopyDocument(ctx, acct, m.Ref, peer, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessages(ctx, acct, chat, []int{m.Ref.MessageID}); err != nil {
		t.Fatal(err)
	}
	if docs := dirFiles(t, dir, "docs"); len(docs) != 1 {
		t.Fatalf("docs holds %d files while the copy exists, want 1", len(docs))
	}
	if err := s.DeleteMessages(ctx, acct, chat, []int{cp.Ref.MessageID}); err != nil {
		t.Fatal(err)
	}
	if docs := dirFiles(t, dir, "docs"); len(docs) != 0 {
		t.Fatalf("docs holds %d files after deleting every message, want 0", len(docs))
	}
}

// TestResendWithDifferentBytesFails: real Telegram silently keeps the first
// bytes of a piece once its 1 MiB pair is complete, so the fake rejects a
// resend with different bytes instead of corrupting silently.
func TestResendWithDifferentBytesFails(t *testing.T) {
	for _, mode := range []struct {
		name string
		opts func(t *testing.T) fake.Options
	}{
		{"memory", func(t *testing.T) fake.Options { return fake.Options{} }},
		{"directory", func(t *testing.T) fake.Options { return fake.Options{Dir: t.TempDir()} }},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			s := fake.New(mode.opts(t))
			full := bytes.Repeat([]byte{1}, tg.PieceSize)
			last := []byte{2, 2, 2}
			id := s.NewUploadID()
			for i, d := range [][]byte{full, last} {
				if err := s.SavePiece(ctx, acct, id, i, 2, d); err != nil {
					t.Fatalf("SavePiece(%d): %v", i, err)
				}
			}
			// Identical resends are no-ops.
			if err := s.SavePiece(ctx, acct, id, 0, 2, bytes.Clone(full)); err != nil {
				t.Fatalf("identical resend: %v", err)
			}
			other := bytes.Clone(full)
			other[100] = 9
			for _, c := range []struct {
				name  string
				piece int
				data  []byte
			}{{"different bytes", 0, other}, {"different last bytes", 1, []byte{2, 2, 3}}, {"shorter last piece", 1, []byte{2, 2}}} {
				if err := s.SavePiece(ctx, acct, id, c.piece, 2, c.data); !errors.Is(err, tg.ErrPieceMismatch) {
					t.Errorf("%s: err = %v, want ErrPieceMismatch", c.name, err)
				}
			}
			m, err := s.SendDocument(ctx, acct, peer, id, 2, "f", "")
			if err != nil {
				t.Fatalf("SendDocument: %v", err)
			}
			got, err := s.ReadRange(ctx, acct, m.Ref, 0, tg.MaxReadLimit)
			if err != nil || !bytes.Equal(got, append(bytes.Clone(full), last...)) {
				t.Fatalf("read back %d bytes, %v; want the first bytes kept", len(got), err)
			}
		})
	}
}
