package recover

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// windowStorage serves one document. hook runs in every read with the number of
// its window.
type windowStorage struct {
	tg.Storage
	content []byte
	hook    func(ctx context.Context, window int) error

	mu             sync.Mutex
	inFlight, peak int
	full           chan struct{} // closed once tg.MaxConcurrentReads are in flight
}

func (s *windowStorage) ReadRange(ctx context.Context, _ tg.AccountID, _ tg.MessageRef, off int64, limit int) ([]byte, error) {
	s.mu.Lock()
	s.inFlight++
	if s.inFlight > s.peak {
		s.peak = s.inFlight
		if s.peak == tg.MaxConcurrentReads {
			close(s.full)
		}
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()
	if err := s.hook(ctx, int(off/tg.MaxReadLimit)); err != nil {
		return nil, err
	}
	return bytes.Clone(s.content[off:min(off+int64(limit), int64(len(s.content)))]), nil
}

func newWindows(windows int, hook func(*windowStorage) func(context.Context, int) error) (*windowStorage, *document) {
	s := &windowStorage{full: make(chan struct{})}
	s.hook = hook(s)
	for i := range windows {
		s.content = append(s.content, bytes.Repeat([]byte{byte(i + 1)}, tg.MaxReadLimit)...)
	}
	s.content = append(s.content, "tail"...)
	h := contenthash.New()
	_, _ = h.Write(s.content)
	size := int64(len(s.content))
	return s, &document{Message: tg.Message{Size: size}, plain: size,
		meta: caption.Meta{Part: 1, Parts: 1, Size: size, PartHash: contenthash.Hex(h.Sum())}}
}

func TestVerifyReadsAhead(t *testing.T) {
	s, doc := newWindows(6, func(s *windowStorage) func(context.Context, int) error {
		return func(_ context.Context, window int) error {
			select {
			case <-s.full:
			case <-time.After(10 * time.Second):
				return tg.ErrForbidden // the reads do not overlap
			}
			// Finish out of order. The hash depends on the order.
			time.Sleep(time.Duration(3-window%4) * 5 * time.Millisecond)
			return nil
		}
	})
	if ok, err := verify(t.Context(), s, 1, doc, nil); !ok || err != nil {
		t.Fatalf("verify = %v, %v", ok, err)
	}
	if s.peak != tg.MaxConcurrentReads {
		t.Fatalf("%d reads at once, want %d", s.peak, tg.MaxConcurrentReads)
	}
	s.content[5*tg.MaxReadLimit] ^= 1
	if ok, err := verify(t.Context(), s, 1, doc, nil); ok || err != nil {
		t.Fatalf("verify of damaged content = %v, %v", ok, err)
	}
}

// Whatever ends a verification, no read may go on after it.
func TestVerifyStopsReadAhead(t *testing.T) {
	block := func(failure error) func(*windowStorage) func(context.Context, int) error {
		return func(s *windowStorage) func(context.Context, int) error {
			return func(ctx context.Context, window int) error {
				if window == 1 && failure != nil {
					select {
					case <-s.full:
						return failure
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				if window == 0 && failure != nil {
					return nil
				}
				<-ctx.Done()
				return ctx.Err()
			}
		}
	}
	for name, tc := range map[string]struct{ failure, want error }{
		"error": {tg.ErrForbidden, tg.ErrForbidden}, "deleted": {tg.ErrNotFound, nil}, "cancelled": {nil, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			s, doc := newWindows(6, block(tc.failure))
			limit := 10 * time.Second
			if tc.failure == nil {
				limit = 50 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			if ok, err := verify(ctx, s, 1, doc, nil); ok || !errors.Is(err, tc.want) {
				t.Fatalf("verify = %v, %v, want %v", ok, err, tc.want)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.inFlight != 0 {
				t.Fatalf("%d reads still running", s.inFlight)
			}
		})
	}
}

// A caption sync can stop after some parts of a file whose modification time
// changed. The file is still complete, and the newest caption is right.
func TestAssembleMixedModificationTimes(t *testing.T) {
	const size = 2*contenthash.SegmentSize + 1
	edited := day.Add(time.Hour)
	for name, first := range map[string]bool{"first part edited": true, "last part edited": false} {
		part := func(no int, offset, mtime int64, isEdited bool) *document {
			d := &document{Message: tg.Message{Date: day}, meta: caption.Meta{User: "owner", Path: "/a", Part: no, Parts: 2,
				Offset: offset, Size: size, MTime: mtime}}
			if isEdited {
				d.EditedAt, d.meta.MTime = &edited, mtime+100
			}
			return d
		}
		f := assemble(map[int][]*document{1: {part(1, 0, 1000, first)}, 2: {part(2, contenthash.SegmentSize, 1000, !first)}})
		if f == nil {
			t.Fatalf("%s: the file was rejected", name)
		}
		if got := f.parts[0][0].meta.MTime; got != 1100 {
			t.Errorf("%s: recovered time %d, want 1100", name, got)
		}
	}
}
