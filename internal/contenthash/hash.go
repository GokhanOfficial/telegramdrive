// Package contenthash computes the segmented BLAKE3 content hash used to
// identify identical files for dedup.
//
// The input is split into consecutive SegmentSize-byte segments (the last one
// may be shorter). Each segment is hashed with BLAKE3-256 and the content hash
// is BLAKE3-256 over the concatenation of the segment digests. Empty input has
// zero segments, so its hash is BLAKE3 of the empty string. The browser
// implementation must match testdata/vectors.json exactly.
package contenthash

import (
	"encoding/hex"

	"github.com/zeebo/blake3"
)

// SegmentSize is the number of input bytes covered by one segment digest.
const SegmentSize = 8 << 20

// Hasher is an io.Writer that streams input into per-segment BLAKE3 hashers.
// It never buffers more than the current segment's BLAKE3 state.
type Hasher struct {
	cur  *blake3.Hasher
	n    int // bytes written into cur
	segs [][32]byte
}

// New returns an empty Hasher.
func New() *Hasher {
	return &Hasher{cur: blake3.New()}
}

// Write implements io.Writer. It never returns an error.
func (h *Hasher) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		take := min(SegmentSize-h.n, len(p))
		_, _ = h.cur.Write(p[:take]) // blake3.Hasher.Write never fails
		h.n += take
		p = p[take:]
		if h.n == SegmentSize {
			h.segs = append(h.segs, digest(h.cur))
			h.cur.Reset()
			h.n = 0
		}
	}
	return total, nil
}

// Segments returns the digests of all segments written so far, including a
// trailing partial segment. It does not change the Hasher state, so more
// data may be written afterwards.
func (h *Hasher) Segments() [][32]byte {
	out := make([][32]byte, len(h.segs), len(h.segs)+1)
	copy(out, h.segs)
	if h.n > 0 {
		out = append(out, digest(h.cur))
	}
	return out
}

// Sum returns the content hash of the data written so far. It does not change
// the Hasher state.
func (h *Hasher) Sum() [32]byte {
	return FromSegments(h.Segments())
}

// FromSegments returns the content hash for the given segment digests:
// BLAKE3-256 of their concatenation.
func FromSegments(segs [][32]byte) [32]byte {
	b := blake3.New()
	for i := range segs {
		_, _ = b.Write(segs[i][:])
	}
	return digest(b)
}

// Hex returns the lowercase hex encoding of a digest.
func Hex(d [32]byte) string {
	return hex.EncodeToString(d[:])
}

// digest returns the current 32-byte BLAKE3 output without modifying h.
func digest(h *blake3.Hasher) [32]byte {
	var d [32]byte
	h.Sum(d[:0])
	return d
}
