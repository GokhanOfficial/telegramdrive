package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// pipelineStorage records saved pieces and in-flight concurrency. hook runs
// before a piece is forwarded and may block or fail it; saved is called after
// a piece succeeded.
type pipelineStorage struct {
	tg.Storage
	hook  func(ctx context.Context, no int) error
	saved func(no int)

	mu       sync.Mutex
	inFlight int
	peak     int
	calls    []int
	pieces   map[int][]byte
}

func (s *pipelineStorage) SavePiece(ctx context.Context, account tg.AccountID, file int64, no, total int, data []byte) error {
	s.mu.Lock()
	s.inFlight++
	s.peak = max(s.peak, s.inFlight)
	s.calls = append(s.calls, no)
	hook, saved := s.hook, s.saved
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()
	if hook != nil {
		if err := hook(ctx, no); err != nil {
			return err
		}
	}
	if err := s.Storage.SavePiece(ctx, account, file, no, total, data); err != nil {
		return err
	}
	s.mu.Lock()
	if s.pieces == nil {
		s.pieces = make(map[int][]byte)
	}
	s.pieces[no] = bytes.Clone(data)
	s.mu.Unlock()
	if saved != nil {
		saved(no)
	}
	return nil
}

// reset installs new hooks and forgets the calls seen so far.
func (s *pipelineStorage) reset(hook func(context.Context, int) error, saved func(int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook, s.saved, s.calls, s.peak = hook, saved, nil, 0
}

func (s *pipelineStorage) stored(t *testing.T, pieces int) []byte {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []byte
	for i := range pieces {
		piece, ok := s.pieces[i]
		if !ok {
			t.Fatalf("piece %d was never saved", i)
		}
		out = append(out, piece...)
	}
	return out
}

type countingReader struct {
	io.Reader
	n atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.n.Add(int64(n))
	return n, err
}

func pipelineServer(t *testing.T, database *db.DB) (*server, *pipelineStorage) {
	s, storage := correctnessServer(t, database)
	wrapped := &pipelineStorage{Storage: storage}
	s.storage = wrapped
	return s, wrapped
}

func pipelinePayload(n int64, seed uint64) []byte {
	data := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{byte(seed)}).Read(data)
	return data
}

func piecesConfirmed(t *testing.T, s *server, u upload) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), s.db.Rebind("SELECT pieces_confirmed FROM upload_parts WHERE upload_id = ? AND part_no = 1"),
		u.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A slow first piece must not stall the window: the other workers keep
// sending, the producer reads and stages the next segment meanwhile, and the
// durable checkpoint never claims pieces after the unacknowledged one.
func TestUploadPipelineOverlapsSegmentsAndKeepsPrefix(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := pipelineServer(t, database)
		u := correctnessUpload(t, s, "pipelined", plainChunkSize+1)
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(ctx, u, &p); err != nil {
			t.Fatal(err)
		}
		data := pipelinePayload(plainChunkSize, 1)
		pieces := int(plainChunkSize / tg.PieceSize)
		release, others := make(chan struct{}), make(chan struct{})
		var succeeded atomic.Int32
		storage.reset(func(ctx context.Context, no int) error {
			if no == 0 {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}, func(no int) {
			if no != 0 && int(succeeded.Add(1)) == pieces-1 {
				close(others)
			}
		})
		body := &countingReader{Reader: bytes.NewReader(data)}
		done := make(chan error, 1)
		go func() { done <- s.streamPieces(ctx, u, &p, 0, plainChunkSize, body, func() {}) }()
		waitFor(t, others, "pieces after the blocked one")
		if got := body.n.Load(); got != plainChunkSize {
			t.Fatalf("read %d bytes while piece 0 was in flight, want both segments (%d)", got, plainChunkSize)
		}
		if got := piecesConfirmed(t, s, u); got != 0 {
			t.Fatalf("pieces_confirmed = %d before piece 0 was acknowledged", got)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := piecesConfirmed(t, s, u); got != pieces || p.ConfirmedPieces != pieces {
			t.Fatalf("pieces_confirmed = %d (memory %d), want %d", got, p.ConfirmedPieces, pieces)
		}
		if storage.peak > uploadPiecesInFlight {
			t.Fatalf("%d pieces in flight, limit %d", storage.peak, uploadPiecesInFlight)
		}
		if !bytes.Equal(storage.stored(t, pieces), data) {
			t.Fatal("saved pieces differ from the payload")
		}
	})
}

// failOnce fails piece fail after the next three pieces have been saved, so
// later pieces complete out of order before the failure.
func failOnce(storage *pipelineStorage, fail int) error {
	later := make(chan struct{})
	var saved atomic.Int32
	injected := errors.New("injected piece failure")
	storage.reset(func(ctx context.Context, no int) error {
		if no != fail {
			return nil
		}
		select {
		case <-later:
			return injected
		case <-ctx.Done():
			return ctx.Err()
		}
	}, func(no int) {
		if no > fail && no <= fail+3 && saved.Add(1) == 3 {
			close(later)
		}
	})
	return injected
}

func TestUploadPipelineFailureConfirmsContiguousPrefixAndResumes(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := pipelineServer(t, database)
		u := correctnessUpload(t, s, "failure", 2*plainChunkSize)
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(ctx, u, &p); err != nil {
			t.Fatal(err)
		}
		data := pipelinePayload(plainChunkSize, 2)
		injected := failOnce(storage, 5)
		err := s.streamPieces(ctx, u, &p, 0, plainChunkSize, bytes.NewReader(data), func() {})
		if !errors.Is(err, injected) {
			t.Fatalf("stream error = %v, want the injected failure", err)
		}
		if got := piecesConfirmed(t, s, u); got != 5 || p.ConfirmedPieces != 5 {
			t.Fatalf("pieces_confirmed = %d (memory %d), want the contiguous prefix 5", got, p.ConfirmedPieces)
		}
		resumed := correctnessPart(t, s, u)
		if got := resumed.confirmed(u); got != 0 {
			t.Fatalf("resume offset = %d, want 0 (prefix ends inside segment 0)", got)
		}
		storage.reset(nil, nil)
		if err := s.streamPieces(ctx, u, &resumed, 0, plainChunkSize, bytes.NewReader(data), func() {}); err != nil {
			t.Fatal(err)
		}
		storage.mu.Lock()
		lowest := storage.calls[0]
		for _, no := range storage.calls {
			lowest = min(lowest, no)
		}
		storage.mu.Unlock()
		if lowest != 5 {
			t.Fatalf("resume resent from piece %d, want 5", lowest)
		}
		if got := piecesConfirmed(t, s, u); got != 32 {
			t.Fatalf("pieces_confirmed = %d after resume, want 32", got)
		}
		if !bytes.Equal(storage.stored(t, 32), data) {
			t.Fatal("resumed pieces differ from the payload")
		}
	})
}

// A worker can take a piece from the queue and only get to run after a later
// piece failed. That piece still belongs to the prefix and must be sent, while
// pieces after the failure must not be.
func TestUploadPipelineSendsPiecesBeforeAFailure(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := pipelineServer(t, database)
		u := correctnessUpload(t, s, "late-worker", plainChunkSize)
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(ctx, u, &p); err != nil {
			t.Fatal(err)
		}
		storage.reset(nil, nil)
		injected := errors.New("injected piece failure")
		data := pipelinePayload(plainChunkSize, 6)
		pipe := s.startPiecePipeline(ctx, u, &p, true)
		pipe.complete(2, injected)
		var owner sync.WaitGroup
		for _, no := range []int{0, 1, 3} {
			owner.Add(1)
			pipe.queue <- pieceJob{index: no, data: data[no*tg.PieceSize : (no+1)*tg.PieceSize], owner: &owner}
		}
		if err := pipe.finish(); !errors.Is(err, injected) {
			t.Fatalf("finish = %v, want the injected failure", err)
		}
		if got := piecesConfirmed(t, s, u); got != 2 || p.ConfirmedPieces != 2 {
			t.Fatalf("pieces_confirmed = %d (memory %d), want 2", got, p.ConfirmedPieces)
		}
		if slices.Contains(storage.calls, 3) {
			t.Fatal("a piece after the failure was sent")
		}
	})
}

// An encrypted part fails mid-segment in its second request. The resume
// restarts inside that request, the third request joins the persisted
// ciphertext tail, and Telegram receives exactly the TGDE stream.
func TestUploadPipelineEncryptedTailResume(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := pipelineServer(t, database)
		correctnessSQL(t, s, "UPDATE settings SET value_json = '{}' WHERE key = ?", encryptionSetting)
		correctnessSQL(t, s, "UPDATE channels SET is_vault_published = TRUE")
		key, err := tgcrypto.NewMasterKey()
		if err != nil {
			t.Fatal(err)
		}
		s.crypto.RequireUnlock, s.unlockedKey = true, &key
		size := int64(2*plainChunkSize + 1<<20 + 123)
		u := correctnessUpload(t, s, "encrypted", size)
		if !u.Encrypted {
			t.Fatal("upload is not encrypted")
		}
		data := pipelinePayload(size, 3)
		put := func(start int64) error {
			t.Helper()
			p := correctnessPart(t, s, u)
			if got := p.confirmed(u); got != start {
				t.Fatalf("resume offset = %d, want %d", got, start)
			}
			end := min(p.Size, (start/u.chunkSize()+1)*u.chunkSize())
			return s.storeChunk(ctx, u, &p, 1, "owner", start, end, bytes.NewReader(data[start:end]), func() {})
		}
		if err := put(0); err != nil {
			t.Fatal(err)
		}
		var tail []byte
		if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT chunk_tail FROM upload_parts WHERE upload_id = ?"), u.ID).Scan(&tail); err != nil {
			t.Fatal(err)
		}
		firstStored := int64(plainChunkSize) + plainChunkSize/tgcrypto.BlockSize*tgcrypto.TagSize + tgcrypto.HeaderSize
		if want := firstStored % tg.PieceSize; int64(len(tail)) != want || piecesConfirmed(t, s, u) != int(firstStored/tg.PieceSize) {
			t.Fatalf("chunk tail %d bytes, want %d", len(tail), want)
		}
		fail := int(firstStored/tg.PieceSize) + 20 // inside the request's second segment
		injected := failOnce(storage, fail)
		if err := put(plainChunkSize); !errors.Is(err, injected) {
			t.Fatalf("second request error = %v, want the injected failure", err)
		}
		if got := piecesConfirmed(t, s, u); got != fail {
			t.Fatalf("pieces_confirmed = %d, want the contiguous prefix %d", got, fail)
		}
		storage.reset(nil, nil)
		// The prefix covers the request's first segment: resume after it.
		if err := put(plainChunkSize + 8<<20); err != nil {
			t.Fatal(err)
		}
		if err := put(2 * plainChunkSize); err != nil {
			t.Fatal(err)
		}
		p := correctnessPart(t, s, u)
		if p.Message == nil {
			t.Fatal("part was not published")
		}
		enc, err := tgcrypto.NewBlockEncrypter(key, u.Header)
		if err != nil {
			t.Fatal(err)
		}
		want, err := enc.EncryptBlocks(bytes.Clone(u.Header), data, 0, size)
		if err != nil {
			t.Fatal(err)
		}
		if got := storage.stored(t, p.Pieces); !bytes.Equal(got, want) {
			t.Fatalf("Telegram received %d stored bytes that differ from the TGDE stream (%d bytes)", len(got), len(want))
		}
	})
}

func TestUploadPipelineCancellation(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := pipelineServer(t, database)
		u := correctnessUpload(t, s, "cancelled", plainChunkSize+1)
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(t.Context(), u, &p); err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{}, 64)
		storage.reset(func(ctx context.Context, no int) error {
			entered <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- s.streamPieces(ctx, u, &p, 0, plainChunkSize, bytes.NewReader(pipelinePayload(plainChunkSize, 4)), func() {})
		}()
		for range uploadPiecesInFlight {
			waitFor(t, (<-chan struct{})(entered), "a full window")
		}
		select {
		case <-entered:
			t.Fatal("more pieces entered than the window allows")
		case <-time.After(50 * time.Millisecond):
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("stream error = %v, want context.Canceled", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("stream did not stop after cancellation")
		}
		if got := piecesConfirmed(t, s, u); got != 0 {
			t.Fatalf("pieces_confirmed = %d after cancellation", got)
		}
	})
}

func TestUploadPipelineUnverifiedPutDoesNotEnqueueFinalize(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := pipelineServer(t, database)
		u := correctnessUpload(t, s, "unverified", plainChunkSize)
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(t.Context(), u, &p); err != nil {
			t.Fatal(err)
		}
		storage.reset(nil, nil)
		if err := s.streamPiecesWithPublish(t.Context(), u, &p, 0, plainChunkSize, bytes.NewReader(pipelinePayload(plainChunkSize, 5)), func() {}, false); err != nil {
			t.Fatalf("streamPiecesWithPublish: %v", err)
		}
		var count int
		if err := s.db.QueryRowContext(t.Context(), s.db.Rebind("SELECT COUNT(*) FROM jobs WHERE kind = ?"), finalizeUploadJob).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("finalize_upload jobs = %d, want 0 when publish=false", count)
		}
	})
}
