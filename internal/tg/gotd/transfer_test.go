package gotd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const (
	testChannel = int64(777)
	testDocSize = 3*tg.MaxReadLimit/2 + 100 // two read windows, the last short
)

var testPeer = &tdtg.InputPeerChannel{ChannelID: testChannel, AccessHash: 1}

// docMsg is a channel message carrying a document stored in DC dc.
func docMsg(id int, fileRef string, dc int, name, caption string) *tdtg.Message {
	m := channelMsg(id, testChannel, caption, 1_700_000_000)
	m.Media = &tdtg.MessageMediaDocument{Document: &tdtg.Document{
		ID:            1000 + int64(id),
		AccessHash:    2000 + int64(id),
		FileReference: []byte(fileRef),
		DCID:          dc,
		Size:          testDocSize,
		MimeType:      "application/octet-stream",
		Attributes:    []tdtg.DocumentAttributeClass{&tdtg.DocumentAttributeFilename{FileName: name}},
	}}
	return m
}

// getMessage expects channels.getMessages for message id and answers with m.
func getMessage(id int, m tdtg.MessageClass) step {
	return expect(func(t *testing.T, req *tdtg.ChannelsGetMessagesRequest) {
		t.Helper()
		if !reflect.DeepEqual(req.ID, []tdtg.InputMessageClass{&tdtg.InputMessageID{ID: id}}) {
			t.Errorf("channels.getMessages ids = %v, want [%d]", req.ID, id)
		}
	}, &tdtg.MessagesChannelMessages{Messages: []tdtg.MessageClass{m}})
}

// getFile expects upload.getFile of message id's document with the given
// file reference and window, and answers with data.
func getFile(id int, fileRef string, offset int64, limit int, data []byte) step {
	return expect(func(t *testing.T, req *tdtg.UploadGetFileRequest) {
		t.Helper()
		checkGetFile(t, req, id, fileRef, offset, limit)
	}, &tdtg.UploadFile{Type: &tdtg.StorageFileUnknown{}, Bytes: data})
}

// getFileFails is getFile answered with err.
func getFileFails(id int, fileRef string, err error) step {
	return func(t *testing.T, in bin.Encoder) (bin.Encoder, error) {
		t.Helper()
		req, ok := in.(*tdtg.UploadGetFileRequest)
		if !ok {
			t.Fatalf("request %T, want upload.getFile", in)
		}
		checkGetFile(t, req, id, fileRef, req.Offset, req.Limit)
		return nil, err
	}
}

func checkGetFile(t *testing.T, req *tdtg.UploadGetFileRequest, id int, fileRef string, offset int64, limit int) {
	t.Helper()
	want := &tdtg.InputDocumentFileLocation{ID: 1000 + int64(id), AccessHash: 2000 + int64(id), FileReference: []byte(fileRef)}
	if !reflect.DeepEqual(req.Location, want) {
		t.Errorf("upload.getFile location = %+v, want %+v", req.Location, want)
	}
	if req.Precise || req.CDNSupported || req.Offset != offset || req.Limit != limit {
		t.Errorf("upload.getFile precise %v, cdn %v, offset %d, limit %d; want imprecise, no cdn, %d, %d",
			req.Precise, req.CDNSupported, req.Offset, req.Limit, offset, limit)
	}
}

func boolTrue() *tdtg.BoolTrue { return &tdtg.BoolTrue{} }

// sentDoc answers messages.sendMedia with the message m, as Telegram does.
func sentDoc(t *testing.T, check func(t *testing.T, req *tdtg.MessagesSendMediaRequest), m *tdtg.Message) step {
	return func(t *testing.T, in bin.Encoder) (bin.Encoder, error) {
		t.Helper()
		req, ok := in.(*tdtg.MessagesSendMediaRequest)
		if !ok {
			t.Fatalf("request %T, want messages.sendMedia", in)
		}
		if !reflect.DeepEqual(req.Peer, testPeer) || !req.Silent || req.RandomID == 0 {
			t.Errorf("sendMedia peer %v, silent %v, random id %d; want channel 777, silent, random id set", req.Peer, req.Silent, req.RandomID)
		}
		check(t, req)
		return &tdtg.Updates{Updates: []tdtg.UpdateClass{
			&tdtg.UpdateMessageID{ID: m.ID, RandomID: req.RandomID},
			&tdtg.UpdateNewChannelMessage{Message: m},
		}}, nil
	}
}

func TestSavePieceValidatesAndSavesBigFileParts(t *testing.T) {
	data := bytes.Repeat([]byte{7}, tg.PieceSize)
	s, _ := testStorage(t, true,
		expect(func(t *testing.T, req *tdtg.UploadSaveBigFilePartRequest) {
			if req.FileID != 99 || req.FilePart != 1 || req.FileTotalParts != 3 || !bytes.Equal(req.Bytes, data) {
				t.Errorf("saveBigFilePart = id %d, part %d/%d, %d bytes; want 99, 1/3, %d bytes",
					req.FileID, req.FilePart, req.FileTotalParts, len(req.Bytes), len(data))
			}
		}, boolTrue()),
		fail[*tdtg.UploadSaveBigFilePartRequest](tgerr.New(400, "FILE_PART_INVALID")),
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, &tdtg.BoolFalse{}),
		// Totals above the account's limit (4000 pieces without Premium).
		fail[*tdtg.UploadSaveBigFilePartRequest](tgerr.New(400, "FILE_PARTS_INVALID")),
	)
	ctx := context.Background()
	if err := s.SavePiece(ctx, testAcct, 99, 1, 3, data); err != nil {
		t.Fatalf("SavePiece: %v", err)
	}
	// Invalid pieces make no call.
	bad := []struct {
		name         string
		piece, total int
		size         int
	}{
		{"inconsistent total", 0, 4, tg.PieceSize},
		{"negative index", -1, 3, tg.PieceSize},
		{"index equals total", 3, 3, 10},
		{"zero total", 0, 0, 10},
		{"total above premium limit", 0, tg.PremiumMaxPieces + 1, tg.PieceSize},
		{"short non-last piece", 0, 3, tg.PieceSize - 1},
		{"empty last piece", 2, 3, 0},
		{"long last piece", 2, 3, tg.PieceSize + 1},
	}
	for _, c := range bad {
		if err := s.SavePiece(ctx, testAcct, 99, c.piece, c.total, make([]byte, c.size)); !errors.Is(err, tg.ErrBadPiece) {
			t.Errorf("%s: %v, want ErrBadPiece", c.name, err)
		}
	}
	if err := s.SavePiece(ctx, testAcct, 99, 2, 3, []byte{1}); err == nil || !tgerr.Is(err, "FILE_PART_INVALID") {
		t.Errorf("SavePiece answered FILE_PART_INVALID: %v, want the RPC error", err)
	}
	if err := s.SavePiece(ctx, testAcct, 99, 2, 3, []byte{1}); err == nil {
		t.Error("SavePiece answered false: no error")
	}
	err := s.SavePiece(ctx, testAcct, 100, tg.BotMaxPieces, tg.BotMaxPieces+1, []byte{1})
	if !errors.Is(err, tg.ErrBadPiece) || errors.Is(err, tg.ErrUploadIncomplete) || !tgerr.Is(err, "FILE_PARTS_INVALID") {
		t.Errorf("SavePiece answered FILE_PARTS_INVALID: %v, want ErrBadPiece (only) keeping the RPC error", err)
	}
}

func TestUploadTotalsAreForgottenAfterADay(t *testing.T) {
	s, _ := testStorage(t, true,
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()),
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()),
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()),
	)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.SavePiece(ctx, testAcct, 1, 0, 1, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePiece(ctx, testAcct, 2, 0, 1, []byte{1}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(uploadTTL + time.Minute)
	// Upload 1 is forgotten: another total is accepted.
	if err := s.SavePiece(ctx, testAcct, 1, 1, 2, []byte{1}); err != nil {
		t.Fatalf("SavePiece after a day: %v", err)
	}
	s.upMu.Lock()
	n := len(s.uploads)
	s.upMu.Unlock()
	if n != 1 {
		t.Fatalf("%d uploads tracked after a day, want 1 (the expired ones dropped)", n)
	}
}

func TestSendDocument(t *testing.T) {
	sent := docMsg(42, "ref1", 2, "file.bin", "cap")
	s, _ := testStorage(t, true,
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()),
		sentDoc(t, func(t *testing.T, req *tdtg.MessagesSendMediaRequest) {
			want := &tdtg.InputMediaUploadedDocument{
				File:       &tdtg.InputFileBig{ID: 99, Parts: 1, Name: "file.bin"},
				ForceFile:  true,
				MimeType:   "application/octet-stream",
				Attributes: []tdtg.DocumentAttributeClass{&tdtg.DocumentAttributeFilename{FileName: "file.bin"}},
			}
			if !reflect.DeepEqual(req.Media, want) || req.Message != "cap" {
				t.Errorf("sendMedia media %+v, message %q; want %+v, cap", req.Media, req.Message, want)
			}
		}, sent),
		// The sent document is read without fetching its message.
		getFile(42, "ref1", 0, tg.MaxReadLimit, []byte("data")),
		// The upload is forgotten after the send: its id takes any total.
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()),
	)
	s.peers.set(testAcct, testChannel, 1)
	dcs := recordFileDCs(s)
	ctx := context.Background()
	if err := s.SavePiece(ctx, testAcct, 99, 0, 1, []byte{1}); err != nil {
		t.Fatal(err)
	}
	m, err := s.SendDocument(ctx, testAcct, tg.Peer{ChannelID: testChannel}, 99, 1, "file.bin", "cap")
	if err != nil {
		t.Fatalf("SendDocument: %v", err)
	}
	want := tg.Message{Ref: tg.MessageRef{Channel: testChannel, MessageID: 42}, FileName: "file.bin", Size: testDocSize,
		Caption: "cap", Text: "cap", HasDocument: true, Date: time.Unix(1_700_000_000, 0)}
	if !m.Date.Equal(want.Date) {
		t.Errorf("date %v, want %v", m.Date, want.Date)
	}
	m.Date, want.Date = time.Time{}, time.Time{}
	if m != want {
		t.Fatalf("SendDocument = %+v, want %+v", m, want)
	}
	got, err := s.ReadRange(ctx, testAcct, want.Ref, 0, tg.MaxReadLimit)
	if err != nil || string(got) != "data" {
		t.Fatalf("ReadRange = %q, %v; want data", got, err)
	}
	if d := dcs(); !reflect.DeepEqual(d, []int{2}) {
		t.Errorf("file DCs = %v, want [2] (the document's DC)", d)
	}
	if err := s.SavePiece(ctx, testAcct, 99, 0, 5, make([]byte, tg.PieceSize)); err != nil {
		t.Fatalf("SavePiece under a sent upload id: %v", err)
	}
}

func TestSendDocumentIncomplete(t *testing.T) {
	s, _ := testStorage(t, true,
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()),
		fail[*tdtg.MessagesSendMediaRequest](tgerr.New(400, "FILE_PART_1_MISSING")),
		expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()),
	)
	s.peers.set(testAcct, testChannel, 1)
	ctx := context.Background()
	peer := tg.Peer{ChannelID: testChannel}
	if err := s.SavePiece(ctx, testAcct, 5, 0, 2, make([]byte, tg.PieceSize)); err != nil {
		t.Fatal(err)
	}
	// A total other than the saved pieces' fails without a call.
	if _, err := s.SendDocument(ctx, testAcct, peer, 5, 3, "f", ""); !errors.Is(err, tg.ErrUploadIncomplete) {
		t.Fatalf("SendDocument with another total: %v, want ErrUploadIncomplete", err)
	}
	if _, err := s.SendDocument(ctx, testAcct, peer, 5, 2, "f", ""); !errors.Is(err, tg.ErrUploadIncomplete) || !tgerr.Is(err, "FILE_PART_MISSING") {
		t.Fatalf("SendDocument with piece 1 missing: %v, want ErrUploadIncomplete keeping the RPC error", err)
	}
	// The failed send keeps the upload's total.
	if err := s.SavePiece(ctx, testAcct, 5, 1, 3, []byte{1}); !errors.Is(err, tg.ErrBadPiece) {
		t.Fatalf("SavePiece with another total after a failed send: %v, want ErrBadPiece", err)
	}
	if err := s.SavePiece(ctx, testAcct, 5, 1, 2, []byte{1}); err != nil {
		t.Fatal(err)
	}
}

func TestSendsWithTransportErrorsAreOutcomeUnknown(t *testing.T) {
	src := docMsg(10, "ref", 2, "a.bin", "")
	s, _ := testStorage(t, true,
		fail[*tdtg.MessagesSendMessageRequest](io.ErrUnexpectedEOF),
		fail[*tdtg.MessagesSendMediaRequest](io.ErrUnexpectedEOF),
		getMessage(10, src),
		fail[*tdtg.MessagesSendMediaRequest](io.ErrUnexpectedEOF),
		// RPC errors are answers: the message was not posted.
		fail[*tdtg.MessagesSendMediaRequest](tgerr.New(403, "CHAT_WRITE_FORBIDDEN")),
	)
	s.peers.set(testAcct, testChannel, 1)
	ctx := context.Background()
	peer := tg.Peer{ChannelID: testChannel}
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, tg.ErrOutcomeUnknown) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s with a transport error: %v, want ErrOutcomeUnknown keeping the cause", name, err)
		}
	}
	_, err := s.SendText(ctx, testAcct, peer, "x")
	check("SendText", err)
	_, err = s.SendDocument(ctx, testAcct, peer, 1, 1, "f", "")
	check("SendDocument", err)
	_, err = s.CopyDocument(ctx, testAcct, tg.MessageRef{Channel: testChannel, MessageID: 10}, peer, "")
	check("CopyDocument", err)
	_, err = s.SendDocument(ctx, testAcct, peer, 1, 1, "f", "")
	if !errors.Is(err, tg.ErrForbidden) || errors.Is(err, tg.ErrOutcomeUnknown) {
		t.Errorf("SendDocument answered CHAT_WRITE_FORBIDDEN: %v, want ErrForbidden only", err)
	}
}

// TestSendsWithServerFailuresAreOutcomeUnknown: an internal error (500) or
// a timeout (-503) of Telegram does not say whether the message was posted.
func TestSendsWithServerFailuresAreOutcomeUnknown(t *testing.T) {
	src := docMsg(10, "ref", 2, "a.bin", "")
	internal := tgerr.New(500, "INTERNAL")
	timeout := tgerr.New(-503, "Timeout")
	s, _ := testStorage(t, true,
		fail[*tdtg.MessagesSendMessageRequest](timeout),
		fail[*tdtg.MessagesSendMediaRequest](internal),
		getMessage(10, src),
		fail[*tdtg.MessagesSendMediaRequest](timeout),
		fail[*tdtg.MessagesSendMessageRequest](tgerr.New(500, "RPC_CALL_FAIL")),
	)
	s.peers.set(testAcct, testChannel, 1)
	ctx := context.Background()
	peer := tg.Peer{ChannelID: testChannel}
	check := func(name, rpc string, err error) {
		t.Helper()
		if !errors.Is(err, tg.ErrOutcomeUnknown) || !tgerr.Is(err, rpc) {
			t.Errorf("%s answered %s: %v, want ErrOutcomeUnknown keeping the RPC error", name, rpc, err)
		}
	}
	_, err := s.SendText(ctx, testAcct, peer, "x")
	check("SendText", "Timeout", err)
	_, err = s.SendDocument(ctx, testAcct, peer, 1, 1, "f", "")
	check("SendDocument", "INTERNAL", err)
	_, err = s.CopyDocument(ctx, testAcct, tg.MessageRef{Channel: testChannel, MessageID: 10}, peer, "")
	check("CopyDocument", "Timeout", err)
	_, err = s.SendText(ctx, testAcct, peer, "x")
	check("SendText", "RPC_CALL_FAIL", err)
}

func TestSendErrClassification(t *testing.T) {
	transport := io.ErrUnexpectedEOF
	server := tgerr.New(500, "INTERNAL")
	permanent := tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	for _, tc := range []struct {
		name      string
		in        error
		unknown   bool
		wantCause error
	}{
		{name: "nil", in: nil},
		{name: "transport failure", in: transport, unknown: true, wantCause: transport},
		{name: "server failure", in: server, unknown: true, wantCause: server},
		{name: "permanent RPC answer", in: permanent, wantCause: permanent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sendErr(tc.in)
			if tc.unknown != errors.Is(got, tg.ErrOutcomeUnknown) {
				t.Fatalf("sendErr(%v) = %v, ErrOutcomeUnknown match = %v, want %v", tc.in, got, errors.Is(got, tg.ErrOutcomeUnknown), tc.unknown)
			}
			if tc.wantCause != nil && !errors.Is(got, tc.wantCause) {
				t.Fatalf("sendErr(%v) = %v, want original cause preserved", tc.in, got)
			}
			if tc.in == nil && got != nil {
				t.Fatalf("sendErr(nil) = %v, want nil", got)
			}
		})
	}
}

func TestEditCaption(t *testing.T) {
	s, _ := testStorage(t, true,
		expect(func(t *testing.T, req *tdtg.MessagesEditMessageRequest) {
			if msg, ok := req.GetMessage(); !ok || msg != "new" || req.ID != 42 || !reflect.DeepEqual(req.Peer, testPeer) {
				t.Errorf("editMessage = %+v, want message new for 42", req)
			}
		}, &tdtg.Updates{}),
		// An empty caption is sent (flag set) to clear the caption.
		expect(func(t *testing.T, req *tdtg.MessagesEditMessageRequest) {
			if msg, ok := req.GetMessage(); !ok || msg != "" {
				t.Errorf("editMessage message = %q, set %v; want an empty message that is set", msg, ok)
			}
		}, &tdtg.Updates{}),
		fail[*tdtg.MessagesEditMessageRequest](tgerr.New(400, "MESSAGE_ID_INVALID")),
	)
	s.peers.set(testAcct, testChannel, 1)
	ctx := context.Background()
	ref := tg.MessageRef{Channel: testChannel, MessageID: 42}
	if err := s.EditCaption(ctx, testAcct, ref, "new"); err != nil {
		t.Fatalf("EditCaption: %v", err)
	}
	if err := s.EditCaption(ctx, testAcct, ref, ""); err != nil {
		t.Fatalf("EditCaption to empty: %v", err)
	}
	if err := s.EditCaption(ctx, testAcct, ref, "x"); !errors.Is(err, tg.ErrNotFound) {
		t.Fatalf("EditCaption of a missing message: %v, want ErrNotFound", err)
	}
}

func TestCopyDocument(t *testing.T) {
	src := docMsg(10, "ref10", 2, "orig.bin", "orig")
	cp := docMsg(11, "ref11", 2, "orig.bin", "copy")
	cp.Media.(*tdtg.MessageMediaDocument).Document = src.Media.(*tdtg.MessageMediaDocument).Document
	s, _ := testStorage(t, true,
		getMessage(10, src),
		sentDoc(t, func(t *testing.T, req *tdtg.MessagesSendMediaRequest) {
			want := &tdtg.InputMediaDocument{ID: &tdtg.InputDocument{ID: 1010, AccessHash: 2010, FileReference: []byte("ref10")}}
			if !reflect.DeepEqual(req.Media, want) || req.Message != "copy" {
				t.Errorf("sendMedia media %+v, message %q; want %+v, copy", req.Media, req.Message, want)
			}
		}, cp),
		getMessage(12, &tdtg.MessageEmpty{ID: 12}),
		getMessage(13, channelMsg(13, testChannel, "text only", 5)),
	)
	s.peers.set(testAcct, testChannel, 1)
	ctx := context.Background()
	peer := tg.Peer{ChannelID: testChannel}
	m, err := s.CopyDocument(ctx, testAcct, tg.MessageRef{Channel: testChannel, MessageID: 10}, peer, "copy")
	if err != nil {
		t.Fatalf("CopyDocument: %v", err)
	}
	if m.Ref.MessageID != 11 || m.FileName != "orig.bin" || m.Caption != "copy" || m.Size != testDocSize || !m.HasDocument {
		t.Fatalf("CopyDocument = %+v, want message 11, orig.bin, caption copy", m)
	}
	for _, id := range []int{12, 13} {
		if _, err := s.CopyDocument(ctx, testAcct, tg.MessageRef{Channel: testChannel, MessageID: id}, peer, ""); !errors.Is(err, tg.ErrNotFound) {
			t.Errorf("CopyDocument of message %d (missing or no document): %v, want ErrNotFound", id, err)
		}
	}
}

// TestFileReferenceExpiredRefetchesOnce: an expired file reference is
// refreshed from the message once per read; a second expiry is an error.
func TestFileReferenceExpiredRefetchesOnce(t *testing.T) {
	expired := tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	s, _ := testStorage(t, false,
		getMessage(42, docMsg(42, "ref1", 4, "f", "")),
		getFileFails(42, "ref1", expired),
		getMessage(42, docMsg(42, "ref2", 4, "f", "")),
		getFile(42, "ref2", tg.MaxReadLimit, tg.MaxReadLimit, []byte("tail")),
		// Next read: the cached reference expires again, and so does the
		// fresh one.
		getFileFails(42, "ref2", expired),
		getMessage(42, docMsg(42, "ref3", 4, "f", "")),
		getFileFails(42, "ref3", expired),
	)
	s.peers.set(testAcct, testChannel, 1)
	dcs := recordFileDCs(s)
	ctx := context.Background()
	ref := tg.MessageRef{Channel: testChannel, MessageID: 42}
	got, err := s.ReadRange(ctx, testAcct, ref, tg.MaxReadLimit, tg.MaxReadLimit)
	if err != nil || string(got) != "tail" {
		t.Fatalf("ReadRange = %q, %v; want tail after refreshing the reference", got, err)
	}
	if _, err := s.ReadRange(ctx, testAcct, ref, 0, tg.MaxReadLimit); !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
		t.Fatalf("ReadRange with the fresh reference expired too: %v, want FILE_REFERENCE_EXPIRED", err)
	}
	for _, dc := range dcs() {
		if dc != 4 {
			t.Errorf("file DCs = %v, want only 4 (the document's DC)", dcs())
			break
		}
	}
}

func TestReadRange(t *testing.T) {
	s, _ := testStorage(t, true,
		getMessage(42, docMsg(42, "ref", 2, "f", "")),
		getFile(42, "ref", 0, 4096, []byte("a")),
		getFile(42, "ref", tg.MaxReadLimit, tg.MaxReadLimit/2, []byte("b")),
		// Past the end: no call. Then the message is deleted, which drops
		// its cached location.
		expect[*tdtg.ChannelsDeleteMessagesRequest](nil, &tdtg.MessagesAffectedMessages{}),
		getMessage(42, &tdtg.MessageEmpty{ID: 42}),
		getMessage(43, channelMsg(43, testChannel, "text", 5)),
	)
	s.peers.set(testAcct, testChannel, 1)
	ctx := context.Background()
	ref := tg.MessageRef{Channel: testChannel, MessageID: 42}
	for _, w := range []struct {
		offset int64
		limit  int
	}{{4095, 4096}, {-4096, 4096}, {0, 0}, {0, 4095}, {0, 3 * 4096}, {0, 2 * tg.MaxReadLimit}, {tg.MaxReadLimit - 4096, 8192}, {tg.MaxReadLimit / 2, tg.MaxReadLimit}} {
		if _, err := s.ReadRange(ctx, testAcct, ref, w.offset, w.limit); !errors.Is(err, tg.ErrBadRange) {
			t.Errorf("ReadRange(%d, %d): %v, want ErrBadRange", w.offset, w.limit, err)
		}
	}
	if got, err := s.ReadRange(ctx, testAcct, ref, 0, 4096); err != nil || string(got) != "a" {
		t.Fatalf("ReadRange = %q, %v", got, err)
	}
	if got, err := s.ReadRange(ctx, testAcct, ref, tg.MaxReadLimit, tg.MaxReadLimit/2); err != nil || string(got) != "b" {
		t.Fatalf("ReadRange from the cached location = %q, %v", got, err)
	}
	if got, err := s.ReadRange(ctx, testAcct, ref, 2*tg.MaxReadLimit, tg.MaxReadLimit); err != nil || len(got) != 0 {
		t.Fatalf("ReadRange past the end = %q, %v; want nothing", got, err)
	}
	if err := s.DeleteMessages(ctx, testAcct, testChannel, []int{42}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadRange(ctx, testAcct, ref, 0, 4096); !errors.Is(err, tg.ErrNotFound) {
		t.Fatalf("ReadRange of a deleted message: %v, want ErrNotFound", err)
	}
	if _, err := s.ReadRange(ctx, testAcct, tg.MessageRef{Channel: testChannel, MessageID: 43}, 0, 4096); !errors.Is(err, tg.ErrNotFound) {
		t.Fatalf("ReadRange of a text message: %v, want ErrNotFound", err)
	}
}

// TestTransferConcurrencyIsBounded: piece uploads and reads each run at
// most the configured number of calls of an account at once; the piece
// limit depends on the account kind (bot or user).
func TestTransferConcurrencyIsBounded(t *testing.T) {
	cfg := Config{MaxConcurrentPiecesBot: 2, MaxConcurrentPiecesUser: 5, MaxConcurrentReads: 3}
	for _, kind := range []struct {
		name   string
		bot    bool
		pieces int32
	}{{"bot", true, 2}, {"user", false, 5}} {
		t.Run(kind.name, func(t *testing.T) {
			var cur, peak atomic.Int32
			gate := make(chan struct{})
			inv := telegram.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
				n := cur.Add(1)
				defer cur.Add(-1)
				for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
				}
				<-gate
				var res bin.Encoder = boolTrue()
				if _, ok := in.(*tdtg.UploadGetFileRequest); ok {
					res = &tdtg.UploadFile{Type: &tdtg.StorageFileUnknown{}, Bytes: []byte{1}}
				}
				var b bin.Buffer
				if err := res.Encode(&b); err != nil {
					return err
				}
				return out.Decode(&b)
			})
			s := invokerStorage(t, cfg, kind.bot, inv)
			s.learnDocument(testAcct, testChannel, docMsg(42, "ref", 2, "f", ""))
			ctx := context.Background()
			for _, c := range []struct {
				name string
				want int32
				call func(i int) error
			}{
				{"SavePiece", kind.pieces, func(i int) error { return s.SavePiece(ctx, testAcct, int64(i+1), 0, 1, []byte{1}) }},
				{"ReadRange", 3, func(i int) error {
					_, err := s.ReadRange(ctx, testAcct, tg.MessageRef{Channel: testChannel, MessageID: 42}, 0, 4096)
					return err
				}},
			} {
				peak.Store(0)
				var wg sync.WaitGroup
				errs := make([]error, 8)
				for i := range errs {
					wg.Go(func() { errs[i] = c.call(i) })
				}
				waitFor(t, c.name+" calls in flight", func() bool { return cur.Load() == c.want })
				time.Sleep(20 * time.Millisecond) // let any excess call start
				for range errs {
					gate <- struct{}{}
				}
				wg.Wait()
				if err := errors.Join(errs...); err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				if p := peak.Load(); p != c.want {
					t.Errorf("%s: %d calls at once, want %d", c.name, p, c.want)
				}
			}
		})
	}
}

// TestTransferDefaults: the per-account defaults measured by the spike
// (docs/telegram-limits.md): four reads, four
// piece uploads for bots (their upload plateau starts at four) and eight
// for users.
func TestTransferDefaults(t *testing.T) {
	s := New(Config{}, nil, nil)
	defer s.Close()
	if s.cfg.MaxConcurrentReads != 4 || s.cfg.MaxConcurrentPiecesBot != 4 || s.cfg.MaxConcurrentPiecesUser != 8 {
		t.Fatalf("defaults: reads %d, bot pieces %d, user pieces %d; want 4, 4, 8",
			s.cfg.MaxConcurrentReads, s.cfg.MaxConcurrentPiecesBot, s.cfg.MaxConcurrentPiecesUser)
	}
}

// TestFilePoolSizeFollowsMaxConcurrentReads: gotd's file DC pool has as
// many connections as reads may run at once (its default is 4).
func TestFilePoolSizeFollowsMaxConcurrentReads(t *testing.T) {
	for _, c := range []struct {
		reads int
		want  int64
	}{{0, defaultMaxConcurrentReads}, {6, 6}, {16, 16}} {
		s := New(Config{MaxConcurrentReads: c.reads}, nil, nil)
		t.Cleanup(func() { _ = s.Close() })
		opts := s.clientOptions(&account{id: testAcct}, Credentials{}, nil)
		if opts.FilePoolSize != c.want {
			t.Errorf("MaxConcurrentReads %d: FilePoolSize = %d, want %d", c.reads, opts.FilePoolSize, c.want)
		}
	}
}

// TestReadRangeForgetsLocationOfDeletedMessage: when refreshing an expired
// reference finds the message gone, its cached location is dropped.
func TestReadRangeForgetsLocationOfDeletedMessage(t *testing.T) {
	s, _ := testStorage(t, true,
		getFileFails(42, "ref", tgerr.New(400, "FILE_REFERENCE_EXPIRED")),
		getMessage(42, &tdtg.MessageEmpty{ID: 42}),
	)
	s.peers.set(testAcct, testChannel, 1)
	s.learnDocument(testAcct, testChannel, docMsg(42, "ref", 2, "f", ""))
	_, err := s.ReadRange(context.Background(), testAcct, tg.MessageRef{Channel: testChannel, MessageID: 42}, 0, 4096)
	if !errors.Is(err, tg.ErrNotFound) {
		t.Fatalf("ReadRange of a message deleted elsewhere: %v, want ErrNotFound", err)
	}
	s.docMu.Lock()
	n := len(s.docs)
	s.docMu.Unlock()
	if n != 0 {
		t.Fatalf("%d cached locations after the message was found gone, want 0", n)
	}
}

// TestSendWithoutExtractableMessageIsOutcomeUnknown: Telegram accepted the
// send, but its answer carries no message that can be told apart as the one
// posted. The message may exist, so a blind retry (a new random id) could
// duplicate it: the outcome is unknown, not an ordinary failure.
func TestSendWithoutExtractableMessageIsOutcomeUnknown(t *testing.T) {
	src := docMsg(10, "ref", 2, "a.bin", "")
	ambiguous := &tdtg.Updates{Updates: []tdtg.UpdateClass{
		&tdtg.UpdateNewChannelMessage{Message: docMsg(20, "r20", 2, "a.bin", "")},
		&tdtg.UpdateNewChannelMessage{Message: docMsg(21, "r21", 2, "a.bin", "")},
	}}
	s, _ := testStorage(t, true,
		expect[*tdtg.MessagesSendMessageRequest](nil, &tdtg.Updates{}),
		expect[*tdtg.MessagesSendMediaRequest](nil, &tdtg.Updates{}),
		getMessage(10, src),
		expect[*tdtg.MessagesSendMediaRequest](nil, ambiguous),
	)
	s.peers.set(testAcct, testChannel, 1)
	ctx := context.Background()
	peer := tg.Peer{ChannelID: testChannel}
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, tg.ErrOutcomeUnknown) || !strings.Contains(err.Error(), "sent message not found") {
			t.Errorf("%s answered without a recognizable message: %v, want ErrOutcomeUnknown saying why", name, err)
		}
	}
	_, err := s.SendText(ctx, testAcct, peer, "x")
	check("SendText", err)
	_, err = s.SendDocument(ctx, testAcct, peer, 1, 1, "f", "")
	check("SendDocument", err)
	_, err = s.CopyDocument(ctx, testAcct, tg.MessageRef{Channel: testChannel, MessageID: 10}, peer, "")
	check("CopyDocument", err)
}

// TestFileReferenceErrorVariantsAreRefreshed: every file reference error
// gotd recognizes (downloader.IsFileReferenceError: FILE_REFERENCE_*) makes
// the read refresh the reference from the message and retry.
func TestFileReferenceErrorVariantsAreRefreshed(t *testing.T) {
	for _, rpc := range []string{"FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID", "FILE_REFERENCE_0_EXPIRED", "FILE_REFERENCE_EMPTY"} {
		t.Run(rpc, func(t *testing.T) {
			s, _ := testStorage(t, true,
				getFileFails(42, "ref1", tgerr.New(400, rpc)),
				getMessage(42, docMsg(42, "ref2", 2, "f", "")),
				getFile(42, "ref2", 0, 4096, []byte("ok")),
			)
			s.peers.set(testAcct, testChannel, 1)
			s.learnDocument(testAcct, testChannel, docMsg(42, "ref1", 2, "f", ""))
			got, err := s.ReadRange(context.Background(), testAcct, tg.MessageRef{Channel: testChannel, MessageID: 42}, 0, 4096)
			if err != nil || string(got) != "ok" {
				t.Fatalf("ReadRange after %s = %q, %v; want ok after a refresh", rpc, got, err)
			}
		})
	}
}

// cachedRef returns the cached file reference of message 42 for acct.
func cachedRef(s *Storage, acct tg.AccountID) (string, bool) {
	s.docMu.Lock()
	defer s.docMu.Unlock()
	loc, ok := s.docs[docKey{acct, testChannel, 42}]
	return string(loc.ref), ok
}

// TestLateExpiryReusesNewerReference: a read whose reference expired after
// another reader already refreshed it uses the newer reference instead of
// fetching the message again.
func TestLateExpiryReusesNewerReference(t *testing.T) {
	var s *Storage
	s, _ = testStorage(t, true,
		func(t *testing.T, in bin.Encoder) (bin.Encoder, error) {
			// Another reader refreshes while this read is in flight.
			s.learnDocument(testAcct, testChannel, docMsg(42, "ref2", 2, "f", ""))
			return getFileFails(42, "ref1", tgerr.New(400, "FILE_REFERENCE_EXPIRED"))(t, in)
		},
		getFile(42, "ref2", 0, 4096, []byte("ok")), // no channels.getMessages
	)
	s.peers.set(testAcct, testChannel, 1)
	s.learnDocument(testAcct, testChannel, docMsg(42, "ref1", 2, "f", ""))
	got, err := s.ReadRange(context.Background(), testAcct, tg.MessageRef{Channel: testChannel, MessageID: 42}, 0, 4096)
	if err != nil || string(got) != "ok" {
		t.Fatalf("ReadRange = %q, %v; want ok with the newer reference", got, err)
	}
}

// TestFinalExpiryForgetsOnlyTheFailedVersion: when the refreshed reference
// expires too, only the failing account's entry is dropped, and only if it
// is still the version that failed.
func TestFinalExpiryForgetsOnlyTheFailedVersion(t *testing.T) {
	expired := tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	const other = tg.AccountID(8)
	ref := tg.MessageRef{Channel: testChannel, MessageID: 42}

	t.Run("other accounts keep theirs", func(t *testing.T) {
		s, _ := testStorage(t, true,
			getFileFails(42, "ref1", expired),
			getMessage(42, docMsg(42, "ref2", 2, "f", "")),
			getFileFails(42, "ref2", expired),
		)
		s.peers.set(testAcct, testChannel, 1)
		s.learnDocument(testAcct, testChannel, docMsg(42, "ref1", 2, "f", ""))
		s.learnDocument(other, testChannel, docMsg(42, "ref9", 2, "f", ""))
		if _, err := s.ReadRange(context.Background(), testAcct, ref, 0, 4096); !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
			t.Fatalf("ReadRange = %v, want FILE_REFERENCE_EXPIRED", err)
		}
		if r, ok := cachedRef(s, testAcct); ok {
			t.Errorf("failing account still caches %q", r)
		}
		if r, ok := cachedRef(s, other); !ok || r != "ref9" {
			t.Errorf("other account's entry = %q, %v; want ref9 kept", r, ok)
		}
	})

	t.Run("a newer version is kept", func(t *testing.T) {
		var s *Storage
		s, _ = testStorage(t, true,
			getFileFails(42, "ref1", expired),
			getMessage(42, docMsg(42, "ref2", 2, "f", "")),
			func(t *testing.T, in bin.Encoder) (bin.Encoder, error) {
				s.learnDocument(testAcct, testChannel, docMsg(42, "ref3", 2, "f", ""))
				return getFileFails(42, "ref2", expired)(t, in)
			},
		)
		s.peers.set(testAcct, testChannel, 1)
		s.learnDocument(testAcct, testChannel, docMsg(42, "ref1", 2, "f", ""))
		if _, err := s.ReadRange(context.Background(), testAcct, ref, 0, 4096); !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") {
			t.Fatalf("ReadRange = %v, want FILE_REFERENCE_EXPIRED", err)
		}
		if r, ok := cachedRef(s, testAcct); !ok || r != "ref3" {
			t.Errorf("entry = %q, %v; want the newer ref3 kept", r, ok)
		}
	})
}

// TestConcurrentExpiriesCoalesce: reads that fail on the same expired
// reference at once refresh it with one channels.getMessages.
func TestConcurrentExpiriesCoalesce(t *testing.T) {
	const readers = 6
	var expiredReads, fetches atomic.Int32
	reply := func(res bin.Encoder, out bin.Decoder) error {
		var b bin.Buffer
		if err := res.Encode(&b); err != nil {
			return err
		}
		return out.Decode(&b)
	}
	inv := telegram.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		switch req := in.(type) {
		case *tdtg.UploadGetFileRequest:
			if string(req.Location.(*tdtg.InputDocumentFileLocation).FileReference) == "ref1" {
				expiredReads.Add(1)
				return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
			}
			return reply(&tdtg.UploadFile{Type: &tdtg.StorageFileUnknown{}, Bytes: []byte("ok")}, out)
		case *tdtg.ChannelsGetMessagesRequest:
			fetches.Add(1)
			// Answer once every reader has failed (or after a while, so
			// that a reader that never fails cannot hang the test).
			deadline := time.Now().Add(2 * time.Second)
			for expiredReads.Load() < readers && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			return reply(&tdtg.MessagesChannelMessages{Messages: []tdtg.MessageClass{docMsg(42, "ref2", 2, "f", "")}}, out)
		}
		return errors.New("unexpected call")
	})
	s := invokerStorage(t, Config{MaxConcurrentReads: readers}, true, inv)
	s.peers.set(testAcct, testChannel, 1)
	s.learnDocument(testAcct, testChannel, docMsg(42, "ref1", 2, "f", ""))
	var wg sync.WaitGroup
	errs := make([]error, readers)
	for i := range readers {
		wg.Go(func() {
			got, err := s.ReadRange(context.Background(), testAcct, tg.MessageRef{Channel: testChannel, MessageID: 42}, 0, 4096)
			if err == nil && string(got) != "ok" {
				err = errors.New("wrong bytes " + string(got))
			}
			errs[i] = err
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if n := expiredReads.Load(); n != readers {
		t.Fatalf("%d reads failed on the expired reference, want %d (all at once)", n, readers)
	}
	if n := fetches.Load(); n != 1 {
		t.Fatalf("%d channels.getMessages for one expired reference, want 1", n)
	}
}

// TestPeerResolutionWaitHonoursContext: a call waiting for another call's
// access-hash lookup of the same account gives up when its context ends.
func TestPeerResolutionWaitHonoursContext(t *testing.T) {
	gate := make(chan struct{})
	inv := telegram.InvokeFunc(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		var res bin.Encoder
		switch in.(type) {
		case *tdtg.ChannelsGetChannelsRequest:
			<-gate
			res = &tdtg.MessagesChats{Chats: []tdtg.ChatClass{&tdtg.Channel{ID: testChannel, AccessHash: 5, Photo: &tdtg.ChatPhotoEmpty{}}}}
		case *tdtg.ChannelsGetMessagesRequest:
			res = &tdtg.MessagesChannelMessages{}
		default:
			return errors.New("unexpected call")
		}
		var b bin.Buffer
		if err := res.Encode(&b); err != nil {
			return err
		}
		return out.Decode(&b)
	})
	s := invokerStorage(t, Config{}, true, inv)
	first := make(chan error, 1)
	go func() {
		_, err := s.GetMessages(context.Background(), testAcct, testChannel, []int{1})
		first <- err
	}()
	time.Sleep(20 * time.Millisecond) // let the first call start resolving
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() {
		_, err := s.GetMessages(ctx, testAcct, testChannel, []int{1})
		second <- err
	}()
	waited := false
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting call: %v, want its context's deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("a call waiting for the peer lookup ignored its context")
		waited = true
	}
	close(gate)
	if err := <-first; err != nil {
		t.Fatalf("resolving call: %v", err)
	}
	if waited {
		<-second
	}
}

// TestUploadConnectionsSavePiecesThroughHomeDCPool: with UploadConnections
// set, pieces go through the file connection pool of the account's home DC,
// which is sized for them; by default they stay on the main connection.
func TestUploadConnectionsSavePiecesThroughHomeDCPool(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		conns   int
		homeDC  int
		wantDCs []int
	}{{0, 2, nil}, {4, 2, []int{2}}, {4, 0, nil}} {
		s, _ := testStorageWith(t, Config{UploadConnections: c.conns}, true,
			expect[*tdtg.UploadSaveBigFilePartRequest](nil, boolTrue()))
		s.mu.Lock()
		s.accounts[testAcct].homeDC = c.homeDC
		s.mu.Unlock()
		dcs := recordFileDCs(s)
		if err := s.SavePiece(ctx, testAcct, 5, 0, 1, []byte{1}); err != nil {
			t.Fatalf("connections %d: %v", c.conns, err)
		}
		if got := dcs(); !slices.Equal(got, c.wantDCs) {
			t.Errorf("connections %d, home DC %d: file pool DCs %v, want %v", c.conns, c.homeDC, got, c.wantDCs)
		}
	}
	for _, c := range []struct {
		reads, conns int
		want         int64
	}{{4, 0, 4}, {4, 2, 4}, {2, 8, 8}} {
		s := New(Config{MaxConcurrentReads: c.reads, UploadConnections: c.conns}, nil, nil)
		t.Cleanup(func() { _ = s.Close() })
		if got := s.clientOptions(&account{id: testAcct}, Credentials{}, nil).FilePoolSize; got != c.want {
			t.Errorf("reads %d, upload connections %d: FilePoolSize %d, want %d", c.reads, c.conns, got, c.want)
		}
	}
}
