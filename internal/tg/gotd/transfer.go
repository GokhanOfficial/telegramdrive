package gotd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/telegram/downloader"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// Document transfer: uploads (SavePiece, SendDocument), reads (ReadRange),
// captions and copies.

const (
	// uploadTTL is how long the total of an unsent upload is remembered
	// after its last piece. Telegram forgets saved pieces sooner.
	uploadTTL = 24 * time.Hour
	// uploadSweep is how often expired upload totals are dropped.
	uploadSweep = time.Hour

	// docTTL bounds how long a document's file location is cached: a
	// message deleted by another client stays readable at most this long.
	docTTL = 30 * time.Minute
	// maxDocs bounds the cached file locations.
	maxDocs = 4096

	// documentMIME is the MIME type of every uploaded document.
	documentMIME = "application/octet-stream"
)

// NewUploadID implements tg.Storage.
func (s *Storage) NewUploadID() int64 {
	id, err := randomInt64()
	if err != nil {
		panic(err) // crypto/rand does not fail
	}
	return id
}

// SavePiece implements tg.Storage with upload.saveBigFilePart. Pieces of
// one upload may be saved concurrently; at most Config.MaxConcurrentPiecesBot
// (bots) or Config.MaxConcurrentPiecesUser (users) pieces of an account are
// in flight at once.
func (s *Storage) SavePiece(ctx context.Context, acct tg.AccountID, uploadID int64, piece, totalPieces int, data []byte) error {
	if err := checkPiece(piece, totalPieces, len(data)); err != nil {
		return err
	}
	if err := s.trackUpload(acct, uploadID, totalPieces); err != nil {
		return err
	}
	return s.do(ctx, acct, func(a *account) error {
		kind := pieceLimitUser
		if a.bot {
			kind = pieceLimitBot
		}
		release, err := s.slot(ctx, acct, kind)
		if err != nil {
			return err
		}
		defer release()
		api, err := s.pieceAPI(ctx, a)
		if err != nil {
			return err
		}
		ok, err := api.UploadSaveBigFilePart(ctx, &tdtg.UploadSaveBigFilePartRequest{
			FileID:         uploadID,
			FilePart:       piece,
			FileTotalParts: totalPieces,
			Bytes:          data,
		})
		switch {
		case tgerr.Is(err, "FILE_PARTS_INVALID"):
			// The total is above the account's limit (tg.BotMaxPieces
			// without Premium); routing to a capable account is the
			// caller's job.
			return fmt.Errorf("%w: total %d too high for account %d: %w", tg.ErrBadPiece, totalPieces, acct, err)
		case err == nil && !ok:
			err = errors.New("server answered false")
		}
		if err != nil {
			return fmt.Errorf("tg/gotd: save piece %d/%d of upload %d: %w", piece, totalPieces, uploadID, err)
		}
		return nil
	})
}

// pieceAPI is the client that saves a's pieces: its main connection, or with
// Config.UploadConnections its file connection pool to its home DC.
func (s *Storage) pieceAPI(ctx context.Context, a *account) (*tdtg.Client, error) {
	if s.cfg.UploadConnections <= 0 || a.homeDC <= 0 || a.files == nil {
		return a.api, nil
	}
	inv, err := a.files(ctx, a.homeDC)
	if err != nil {
		return nil, fmt.Errorf("tg/gotd: upload connections to DC %d: %w", a.homeDC, err)
	}
	return tdtg.NewClient(inv), nil
}

// checkPiece applies the upload.saveBigFilePart piece rules of package tg.
func checkPiece(piece, total, size int) error {
	switch {
	case total < 1 || total > tg.PremiumMaxPieces:
		return fmt.Errorf("%w: total %d outside 1..%d", tg.ErrBadPiece, total, tg.PremiumMaxPieces)
	case piece < 0 || piece >= total:
		return fmt.Errorf("%w: piece %d outside 0..%d", tg.ErrBadPiece, piece, total-1)
	case piece < total-1 && size != tg.PieceSize:
		return fmt.Errorf("%w: non-last piece %d has %d bytes, want %d", tg.ErrBadPiece, piece, size, tg.PieceSize)
	case size < 1 || size > tg.PieceSize:
		return fmt.Errorf("%w: piece %d has %d bytes, want 1..%d", tg.ErrBadPiece, piece, size, tg.PieceSize)
	}
	return nil
}

// SendDocument implements tg.Storage with messages.sendMedia of the
// uploaded file (inputFileBig). The message is sent silently. Transport
// failures, 500/-503 answers and context cancellation during the send are
// tg.ErrOutcomeUnknown (see sendErr).
func (s *Storage) SendDocument(ctx context.Context, acct tg.AccountID, peer tg.Peer, uploadID int64, totalPieces int, fileName, caption string) (tg.Message, error) {
	if total, ok := s.uploadTotal(acct, uploadID); ok && total != totalPieces {
		return tg.Message{}, fmt.Errorf("%w: upload %d has %d pieces, not %d", tg.ErrUploadIncomplete, uploadID, total, totalPieces)
	}
	var out tg.Message
	err := s.do(ctx, acct, func(a *account) error {
		media := &tdtg.InputMediaUploadedDocument{
			File:       &tdtg.InputFileBig{ID: uploadID, Parts: totalPieces, Name: fileName},
			ForceFile:  true,
			MimeType:   documentMIME,
			Attributes: []tdtg.DocumentAttributeClass{&tdtg.DocumentAttributeFilename{FileName: fileName}},
		}
		m, err := s.sendMedia(ctx, a, peer.ChannelID, media, caption, uploadID)
		if err != nil {
			return err
		}
		out = m
		return nil
	})
	if err != nil {
		return tg.Message{}, err
	}
	s.forgetUpload(acct, uploadID)
	return out, nil
}

// CopyDocument implements tg.Storage: the source is fetched with the
// copying account and its document sent again (inputMediaDocument). Errors
// of the send are mapped like SendDocument's (see sendErr).
func (s *Storage) CopyDocument(ctx context.Context, acct tg.AccountID, src tg.MessageRef, dst tg.Peer, caption string) (tg.Message, error) {
	return s.CopyDocumentWithID(ctx, acct, src, dst, caption, 0)
}

// CopyDocumentWithID lets a caller retain the Telegram random ID while
// reconciling an uncertain send.
func (s *Storage) CopyDocumentWithID(ctx context.Context, acct tg.AccountID, src tg.MessageRef, dst tg.Peer, caption string, randomID int64) (tg.Message, error) {
	var out tg.Message
	err := s.do(ctx, acct, func(a *account) error {
		_, doc, err := s.fetchDocument(ctx, a, src)
		if err != nil {
			return tg.ChannelError{ChannelID: src.Channel, Cause: err}
		}
		media := &tdtg.InputMediaDocument{ID: &tdtg.InputDocument{
			ID:            doc.ID,
			AccessHash:    doc.AccessHash,
			FileReference: doc.FileReference,
		}}
		m, err := s.sendMedia(ctx, a, dst.ChannelID, media, caption, randomID)
		if err != nil {
			return tg.ChannelError{ChannelID: dst.ChannelID, Cause: err}
		}
		out = m
		return nil
	})
	return out, err
}

// sendMedia posts media with caption in channel, silently, and returns the
// new message, whose document location is cached for reads.
func (s *Storage) sendMedia(ctx context.Context, a *account, channel int64, media tdtg.InputMediaClass, caption string, randomID int64) (tg.Message, error) {
	p, err := s.inputPeer(ctx, a, channel)
	if err != nil {
		return tg.Message{}, err
	}
	if randomID == 0 {
		randomID, err = randomInt64()
		if err != nil {
			return tg.Message{}, err
		}
	}
	res, err := a.api.MessagesSendMedia(ctx, &tdtg.MessagesSendMediaRequest{
		Peer:     p,
		Media:    media,
		Message:  caption,
		RandomID: randomID,
		Silent:   true,
	})
	if err != nil {
		return tg.Message{}, s.channelErr(a, channel, sendErr(err))
	}
	s.peers.learnUpdates(a.id, res)
	m, err := sentMessage(res, channel, randomID)
	if err != nil {
		return tg.Message{}, err
	}
	s.learnDocument(a.id, channel, m)
	out, _ := toMessage(channel, m)
	return out, nil
}

// sendErr marks an error of a send as tg.ErrOutcomeUnknown unless it is
// Telegram's answer that the message was not posted. After a transport
// failure the request may have reached Telegram, and an internal error (500)
// or timeout (-503) of Telegram does not say whether it was posted either.
// A context canceled or timed out during the send is reported the same way
// (errors.Is still matches the context error): erring towards "unknown" is
// the safe direction, since callers then reconcile by reading the channel.
func sendErr(err error) error {
	if err == nil {
		return nil
	}
	if rpcErr, ok := tgerr.As(err); ok && rpcErr.Code != 500 && rpcErr.Code != -503 {
		return err
	}
	return fmt.Errorf("%w: %w", tg.ErrOutcomeUnknown, err)
}

// EditCaption implements tg.Storage with messages.editMessage. An empty
// caption clears the caption.
func (s *Storage) EditCaption(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, caption string) error {
	return s.do(ctx, acct, func(a *account) error {
		p, err := s.inputPeer(ctx, a, ref.Channel)
		if err != nil {
			return err
		}
		req := &tdtg.MessagesEditMessageRequest{Peer: p, ID: ref.MessageID}
		req.SetMessage(caption) // sets the flag, also for an empty caption
		_, err = a.api.MessagesEditMessage(ctx, req)
		return s.channelErr(a, ref.Channel, err)
	})
}

// ReadRange implements tg.Storage with upload.getFile (precise false) on the
// document's DC. At most Config.MaxConcurrentReads reads of an account are
// in flight at once. A file reference error (FILE_REFERENCE_*, see
// downloader.IsFileReferenceError) is handled by refreshing the reference
// once (see refreshDocument) and retrying.
func (s *Storage) ReadRange(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	if err := checkWindow(offset, limit); err != nil {
		return nil, err
	}
	release, err := s.slot(ctx, acct, readLimit)
	if err != nil {
		return nil, err
	}
	defer release()
	var out []byte
	err = s.do(ctx, acct, func(a *account) error {
		loc, err := s.document(ctx, a, ref)
		if err != nil {
			return err
		}
		for refreshed := false; ; refreshed = true {
			if offset >= loc.size {
				out = nil
				return nil
			}
			out, err = s.getFile(ctx, a, loc, offset, limit)
			if err == nil || refreshed || !downloader.IsFileReferenceError(err) {
				break
			}
			if loc, err = s.refreshDocument(ctx, a, ref, loc.ref); err != nil {
				return err
			}
		}
		if err != nil {
			if downloader.IsFileReferenceError(err) {
				// Drop this account's entry if it is still the version
				// that failed; other accounts' and newer ones stay.
				s.forgetDocumentVersion(a.id, ref, loc.ref)
			}
			return fmt.Errorf("tg/gotd: read message %d of channel %d at %d: %w", ref.MessageID, ref.Channel, offset, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// getFile reads one window of a document from its DC.
func (s *Storage) getFile(ctx context.Context, a *account, loc docLocation, offset int64, limit int) ([]byte, error) {
	if a.files == nil {
		return nil, errors.New("tg/gotd: no file invoker")
	}
	inv, err := a.files(ctx, loc.dc)
	if err != nil {
		return nil, fmt.Errorf("file DC %d: %w", loc.dc, err)
	}
	res, err := tdtg.NewClient(inv).UploadGetFile(ctx, &tdtg.UploadGetFileRequest{
		Location: &tdtg.InputDocumentFileLocation{ID: loc.id, AccessHash: loc.hash, FileReference: loc.ref},
		Offset:   offset,
		Limit:    limit,
	})
	if err != nil {
		return nil, err
	}
	f, ok := res.(*tdtg.UploadFile)
	if !ok {
		// Only returned to requests that set cdn_supported.
		return nil, fmt.Errorf("upload.getFile returned %T", res)
	}
	return f.Bytes, nil
}

// checkWindow applies the upload.getFile offset/limit rules of package tg.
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

// Concurrency limits of file transfers.

type limitKind int

const (
	pieceLimitBot limitKind = iota
	pieceLimitUser
	readLimit
)

type limitKey struct {
	acct tg.AccountID
	kind limitKind
}

// slot takes a slot of the account's limit of kind, waiting until one is
// free; release gives it back.
func (s *Storage) slot(ctx context.Context, acct tg.AccountID, kind limitKind) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k := limitKey{acct, kind}
	s.limitMu.Lock()
	sem := s.limits[k]
	if sem == nil {
		n := s.cfg.MaxConcurrentReads
		switch kind {
		case pieceLimitBot:
			n = s.cfg.MaxConcurrentPiecesBot
		case pieceLimitUser:
			n = s.cfg.MaxConcurrentPiecesUser
		}
		sem = make(chan struct{}, n)
		s.limits[k] = sem
	}
	s.limitMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Upload bookkeeping: Telegram checks piece totals only at send time, so
// the total of each unsent upload is remembered here.

type uploadKey struct {
	acct tg.AccountID
	id   int64
}

type uploadEntry struct {
	total int
	seen  time.Time // last piece
}

// trackUpload records total for the upload, failing with tg.ErrBadPiece if
// earlier pieces gave another one. Totals are forgotten after a successful
// send or uploadTTL after the last piece.
func (s *Storage) trackUpload(acct tg.AccountID, id int64, total int) error {
	s.upMu.Lock()
	defer s.upMu.Unlock()
	now := s.now()
	if now.Sub(s.upSwept) >= uploadSweep {
		for k, e := range s.uploads {
			if now.Sub(e.seen) >= uploadTTL {
				delete(s.uploads, k)
			}
		}
		s.upSwept = now
	}
	k := uploadKey{acct, id}
	if e, ok := s.uploads[k]; ok && now.Sub(e.seen) < uploadTTL && e.total != total {
		return fmt.Errorf("%w: total %d, earlier pieces of upload %d said %d", tg.ErrBadPiece, total, id, e.total)
	}
	s.uploads[k] = uploadEntry{total: total, seen: now}
	return nil
}

// uploadTotal returns the total of an upload whose pieces were saved.
func (s *Storage) uploadTotal(acct tg.AccountID, id int64) (int, bool) {
	s.upMu.Lock()
	defer s.upMu.Unlock()
	e, ok := s.uploads[uploadKey{acct, id}]
	if !ok || s.now().Sub(e.seen) >= uploadTTL {
		return 0, false
	}
	return e.total, true
}

func (s *Storage) forgetUpload(acct tg.AccountID, id int64) {
	s.upMu.Lock()
	delete(s.uploads, uploadKey{acct, id})
	s.upMu.Unlock()
}

// Document locations: reads need a document's id, access hash, file
// reference and DC, which come with its message. They are cached per
// account so that reading a document does not fetch its message for every
// window.

type docKey struct {
	acct    tg.AccountID
	channel int64
	msg     int
}

type docLocation struct {
	id, hash int64
	ref      []byte // file reference
	dc       int
	size     int64
	at       time.Time // when learned
}

// docRefresh is a fetch of a document's location in progress; the reads
// that need it wait for it (see refreshDocument). loc and err are set
// before done is closed.
type docRefresh struct {
	done chan struct{}
	loc  docLocation
	err  error
}

// cachedDocument returns the unexpired cached location of k.
func (s *Storage) cachedDocument(k docKey) (docLocation, bool) {
	s.docMu.Lock()
	loc, ok := s.docs[k]
	s.docMu.Unlock()
	return loc, ok && s.now().Sub(loc.at) < docTTL
}

// document returns the location of ref's document, from the cache or the
// message.
func (s *Storage) document(ctx context.Context, a *account, ref tg.MessageRef) (docLocation, error) {
	if loc, ok := s.cachedDocument(docKey{a.id, ref.Channel, ref.MessageID}); ok {
		return loc, nil
	}
	return s.refreshDocument(ctx, a, ref, nil)
}

// refreshDocument returns a fresh location of ref's document for account a.
// failed is the file reference a read just failed with (nil: nothing
// cached). If the cache already holds another, unexpired reference (another
// reader refreshed it), that one is used without a fetch. Otherwise the
// message is fetched; concurrent refreshes of the same account and message
// share one fetch, and a waiter whose context ends stops waiting.
func (s *Storage) refreshDocument(ctx context.Context, a *account, ref tg.MessageRef, failed []byte) (docLocation, error) {
	k := docKey{a.id, ref.Channel, ref.MessageID}
	for {
		if loc, ok := s.cachedDocument(k); ok && failed != nil && !bytes.Equal(loc.ref, failed) {
			return loc, nil
		}
		s.docMu.Lock()
		r := s.refreshing[k]
		lead := r == nil
		if lead {
			r = &docRefresh{done: make(chan struct{})}
			s.refreshing[k] = r
		}
		s.docMu.Unlock()
		if lead {
			r.loc, r.err = s.fetchLocation(ctx, a, ref, failed)
			s.docMu.Lock()
			delete(s.refreshing, k)
			s.docMu.Unlock()
			close(r.done)
			return r.loc, r.err
		}
		select {
		case <-r.done:
		case <-ctx.Done():
			return docLocation{}, ctx.Err()
		}
		if errors.Is(r.err, context.Canceled) || errors.Is(r.err, context.DeadlineExceeded) {
			continue // the fetching call gave up; this one has not
		}
		return r.loc, r.err
	}
}

// fetchLocation fetches ref's message and caches its document location
// unless a newer one was cached meanwhile (see putDocument).
func (s *Storage) fetchLocation(ctx context.Context, a *account, ref tg.MessageRef, failed []byte) (docLocation, error) {
	m, doc, err := s.fetchDocument(ctx, a, ref)
	if err != nil {
		if errors.Is(err, tg.ErrNotFound) {
			// The message is gone (or has no document) for every account.
			s.forgetDocuments(ref.Channel, []int{ref.MessageID})
		}
		return docLocation{}, err
	}
	return s.putDocument(docKey{a.id, ref.Channel, m.ID}, s.locationOf(doc), failed), nil
}

// fetchDocument fetches ref's message with channels.getMessages; it must
// carry a document. A missing message, or one without a document, is
// tg.ErrNotFound.
func (s *Storage) fetchDocument(ctx context.Context, a *account, ref tg.MessageRef) (*tdtg.Message, *tdtg.Document, error) {
	in, err := s.inputChannel(ctx, a, ref.Channel)
	if err != nil {
		return nil, nil, err
	}
	res, err := a.api.ChannelsGetMessages(ctx, &tdtg.ChannelsGetMessagesRequest{
		Channel: in,
		ID:      []tdtg.InputMessageClass{&tdtg.InputMessageID{ID: ref.MessageID}},
	})
	if err != nil {
		return nil, nil, s.channelErr(a, ref.Channel, err)
	}
	msgs, ok := res.AsModified()
	if !ok {
		return nil, nil, fmt.Errorf("tg/gotd: channels.getMessages returned %T", res)
	}
	for _, mc := range msgs.GetMessages() {
		if m, ok := mc.(*tdtg.Message); ok && m.ID == ref.MessageID {
			if doc := messageDocument(m); doc != nil {
				return m, doc, nil
			}
			return nil, nil, fmt.Errorf("%w: message %d of channel %d has no document", tg.ErrNotFound, ref.MessageID, ref.Channel)
		}
	}
	return nil, nil, fmt.Errorf("%w: message %d of channel %d", tg.ErrNotFound, ref.MessageID, ref.Channel)
}

func messageDocument(m *tdtg.Message) *tdtg.Document {
	if md, ok := m.Media.(*tdtg.MessageMediaDocument); ok {
		if doc, ok := md.Document.(*tdtg.Document); ok {
			return doc
		}
	}
	return nil
}

// learnDocument caches the location of m's document, if it has one.
func (s *Storage) learnDocument(acct tg.AccountID, channel int64, m *tdtg.Message) (docLocation, bool) {
	doc := messageDocument(m)
	if doc == nil {
		return docLocation{}, false
	}
	return s.putDocument(docKey{acct, channel, m.ID}, s.locationOf(doc), nil), true
}

// locationOf is the location of doc, learned now.
func (s *Storage) locationOf(doc *tdtg.Document) docLocation {
	return docLocation{id: doc.ID, hash: doc.AccessHash, ref: doc.FileReference, dc: doc.DCID, size: doc.Size, at: s.now()}
}

// putDocument caches loc under k and returns it. With failed set (a refresh
// after a read failed with that reference), an unexpired entry holding
// another reference is newer than the failed one and is kept and returned
// instead.
func (s *Storage) putDocument(k docKey, loc docLocation, failed []byte) docLocation {
	now := loc.at
	s.docMu.Lock()
	defer s.docMu.Unlock()
	if cur, ok := s.docs[k]; ok && failed != nil && now.Sub(cur.at) < docTTL && !bytes.Equal(cur.ref, failed) {
		return cur
	}
	if len(s.docs) >= maxDocs {
		for k, l := range s.docs {
			if now.Sub(l.at) >= docTTL {
				delete(s.docs, k)
			}
		}
		for k := range s.docs {
			if len(s.docs) < maxDocs {
				break
			}
			delete(s.docs, k) // an arbitrary one
		}
	}
	s.docs[k] = loc
	return loc
}

// forgetDocumentVersion drops acct's cached location of ref if it still
// holds the file reference version.
func (s *Storage) forgetDocumentVersion(acct tg.AccountID, ref tg.MessageRef, version []byte) {
	k := docKey{acct, ref.Channel, ref.MessageID}
	s.docMu.Lock()
	defer s.docMu.Unlock()
	if cur, ok := s.docs[k]; ok && bytes.Equal(cur.ref, version) {
		delete(s.docs, k)
	}
}

// forgetDocuments drops the cached locations of the messages, for every
// account.
func (s *Storage) forgetDocuments(channel int64, ids []int) {
	gone := make(map[int]bool, len(ids))
	for _, id := range ids {
		gone[id] = true
	}
	s.docMu.Lock()
	defer s.docMu.Unlock()
	for k := range s.docs {
		if k.channel == channel && gone[k.msg] {
			delete(s.docs, k)
		}
	}
}

// forgetAccountDocuments drops the cached locations of an account.
func (s *Storage) forgetAccountDocuments(acct tg.AccountID) {
	s.docMu.Lock()
	defer s.docMu.Unlock()
	for k := range s.docs {
		if k.acct == acct {
			delete(s.docs, k)
		}
	}
}
