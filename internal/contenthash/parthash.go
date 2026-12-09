package contenthash

import (
	"errors"
	"fmt"

	"github.com/zeebo/blake3"

	"github.com/GokhanOfficial/telegramdrive/internal/crypto"
)

// Part hash (caption field ph)
//
// ph identifies the stored (uploaded) bytes of one Telegram part and is
// built so an interrupted upload can resume without re-reading what was
// already sent: ph = BLAKE3-256 over the concatenated BLAKE3-256 digests of
// the part's stored segments, where stored segment j holds the stored bytes
// of plaintext segment j of the part (plaintext segments are SegmentSize
// bytes, the last one shorter).
//
//   - Unencrypted: stored bytes are the plaintext, so the stored segments are
//     the plaintext segments.
//   - Encrypted: a segment's stored bytes are its sealed blocks (each
//     plaintext block plus crypto.TagSize). In part 1 the crypto.HeaderSize
//     header precedes block 0 and belongs to stored segment 0.
//
// Part boundaries are segment boundaries, so every part starts a segment.
// The digests of completed segments are persisted with the upload; a resumed
// upload restarts at the first incomplete segment.

// ErrPartOverflow is returned by SegmentHasher.Write when more bytes are
// written than the part's stored size.
var ErrPartOverflow = errors.New("contenthash: write past the end of the part")

// PartHash returns ph for the given stored-segment digests: BLAKE3-256 of
// their concatenation.
func PartHash(segmentDigests [][32]byte) [32]byte {
	return FromSegments(segmentDigests)
}

// SegmentHasher computes ph from a part's stored bytes, written in order.
// It knows each stored segment's length from the part's plaintext size, so
// callers just stream the bytes they upload.
type SegmentHasher struct {
	sizes []int64 // stored size of every segment of the part
	cur   *blake3.Hasher
	n     int64 // bytes written into the current segment
	segs  [][32]byte
	off   int64 // stored offset of the current segment's start
}

// NewSegmentHasher returns a hasher for a part holding plainSize (> 0)
// plaintext bytes. encrypted selects the sealed layout; header marks part 1
// of an encrypted file, whose stored segment 0 starts with the file header.
// done holds digests of segments already completed by an earlier run; the
// hasher then expects bytes from StoredOffset on.
func NewSegmentHasher(plainSize int64, encrypted, header bool, done [][32]byte) (*SegmentHasher, error) {
	if plainSize <= 0 {
		return nil, fmt.Errorf("contenthash: part plaintext size %d must be positive", plainSize)
	}
	if header && !encrypted {
		return nil, errors.New("contenthash: only encrypted parts carry a header")
	}
	var sizes []int64
	for off := int64(0); off < plainSize; off += SegmentSize {
		p := min(plainSize-off, SegmentSize)
		s := p
		if encrypted {
			s += (p + crypto.BlockSize - 1) / crypto.BlockSize * crypto.TagSize
			if off == 0 && header {
				s += crypto.HeaderSize
			}
		}
		sizes = append(sizes, s)
	}
	if len(done) > len(sizes) {
		return nil, fmt.Errorf("contenthash: %d completed segments, part has %d", len(done), len(sizes))
	}
	h := &SegmentHasher{sizes: sizes, cur: blake3.New(), segs: append([][32]byte(nil), done...)}
	for _, s := range sizes[:len(done)] {
		h.off += s
	}
	return h, nil
}

// Write implements io.Writer. It fails with ErrPartOverflow (consuming
// nothing) if p runs past the end of the part.
func (h *SegmentHasher) Write(p []byte) (int, error) {
	left := -h.n
	for _, s := range h.sizes[len(h.segs):] {
		left += s
	}
	if int64(len(p)) > left {
		return 0, ErrPartOverflow
	}
	total := len(p)
	for len(p) > 0 {
		size := h.sizes[len(h.segs)]
		take := min(size-h.n, int64(len(p)))
		_, _ = h.cur.Write(p[:take]) // blake3.Hasher.Write never fails
		h.n += take
		p = p[take:]
		if h.n == size {
			h.segs = append(h.segs, digest(h.cur))
			h.cur.Reset()
			h.off += size
			h.n = 0
		}
	}
	return total, nil
}

// Digests returns the digests of the completed segments, to be persisted
// for resuming. A partially written segment is not included.
func (h *SegmentHasher) Digests() [][32]byte {
	return append([][32]byte(nil), h.segs...)
}

// StoredOffset is the offset, within the part's stored bytes, of the first
// incomplete segment: where a resumed upload must continue.
func (h *SegmentHasher) StoredOffset() int64 { return h.off }

// Sum returns ph. It fails unless every segment of the part was written.
func (h *SegmentHasher) Sum() ([32]byte, error) {
	if len(h.segs) != len(h.sizes) {
		return [32]byte{}, fmt.Errorf("contenthash: part incomplete: %d of %d segments", len(h.segs), len(h.sizes))
	}
	return PartHash(h.segs), nil
}
