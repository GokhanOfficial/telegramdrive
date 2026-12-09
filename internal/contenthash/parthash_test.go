package contenthash

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/zeebo/blake3"
)

// Stored layout constants written out independently of the crypto package,
// so a change there that would silently alter ph fails here.
const (
	refBlock  = 65536
	refTag    = 16
	refHeader = 93
)

// refStoredSegments splits a part's stored bytes by plaintext segment with
// independent arithmetic: each 8 MiB plaintext segment costs one tag per
// started 64 KiB block when encrypted, and segment 0 of part 1 also carries
// the header.
func refStoredSegments(stored []byte, plainSize int64, encrypted, header bool) [][]byte {
	var out [][]byte
	for off := int64(0); off < plainSize; off += SegmentSize {
		p := min(plainSize-off, SegmentSize)
		n := p
		if encrypted {
			n += (p + refBlock - 1) / refBlock * refTag
			if off == 0 && header {
				n += refHeader
			}
		}
		out = append(out, stored[:n])
		stored = stored[n:]
	}
	if len(stored) != 0 {
		panic("refStoredSegments: stored bytes left over")
	}
	return out
}

func refPartHash(segs [][]byte) [32]byte {
	var concat []byte
	for _, s := range segs {
		d := blake3.Sum256(s)
		concat = append(concat, d[:]...)
	}
	return blake3.Sum256(concat)
}

func storedLen(plainSize int64, encrypted, header bool) int64 {
	total := plainSize
	if encrypted {
		total += (plainSize + refBlock - 1) / refBlock * refTag
		if header {
			total += refHeader
		}
	}
	return total
}

func writeAll(t *testing.T, h *SegmentHasher, data []byte, chunk int) {
	t.Helper()
	for len(data) > 0 {
		n := min(chunk, len(data))
		if _, err := h.Write(data[:n]); err != nil {
			t.Fatalf("Write: %v", err)
		}
		data = data[n:]
	}
}

// TestPartHashUnencryptedMatchesContentHashVectors: for an unencrypted file
// sent as one part, stored bytes are the plaintext, so ph must equal the
// content hash in the shared vectors file.
func TestPartHashUnencryptedMatchesContentHashVectors(t *testing.T) {
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var vs []vector
	if err := json.Unmarshal(raw, &vs); err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if v.Size == 0 {
			continue // zero-byte files have no message, hence no part
		}
		h, err := NewSegmentHasher(int64(v.Size), false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		writeAll(t, h, testData(v.Size), 1<<20+3)
		sum, err := h.Sum()
		if err != nil {
			t.Fatalf("size %d: %v", v.Size, err)
		}
		if got := Hex(sum); got != v.Sum {
			t.Fatalf("size %d: ph %s, want content hash %s", v.Size, got, v.Sum)
		}
		if got := Hex(PartHash(h.Digests())); got != v.Sum {
			t.Fatalf("size %d: PartHash(Digests) %s, want %s", v.Size, got, v.Sum)
		}
	}
}

// partHashVectors freeze ph over the stored layout of encrypted parts. The
// stored bytes are a fixed pattern (ph does not care whether they are real
// ciphertext; only the segment boundaries matter).
var partHashVectors = []struct {
	plainSize         int64
	encrypted, header bool
	ph                string
}{
	{1, true, true, "62148c13c8180086d1e15784a2c35fe43850c8912c73a365a58e38a11a37879c"},
	{SegmentSize, true, false, "475fb87b04554d8df80e0a92adf50960ccdd8c18d70689a99c485a4040dc70b0"},
	{2*SegmentSize + 70000, true, true, "73fdcbc34c2c7319fae0a824c8a12a9cd7a123f796b777385a0adc7a65c7f6a9"},
	{2*SegmentSize + 70000, true, false, "6cc31bc31328bb141876e91d1fc87ff843db4aff6a2b58ef2cfbe4c1f2aeb849"},
	{SegmentSize + 1, false, false, "39408a2db406ee79e37024bc87b2da5bbb4ecc615b45f113f8e6c6ac72c62330"},
}

func TestPartHashVectors(t *testing.T) {
	for _, v := range partHashVectors {
		stored := testData(int(storedLen(v.plainSize, v.encrypted, v.header)))
		want := refPartHash(refStoredSegments(stored, v.plainSize, v.encrypted, v.header))
		if Hex(want) != v.ph {
			t.Errorf("plain %d enc=%v header=%v: reference ph %s, frozen vector %s", v.plainSize, v.encrypted, v.header, Hex(want), v.ph)
			continue
		}
		h, err := NewSegmentHasher(v.plainSize, v.encrypted, v.header, nil)
		if err != nil {
			t.Fatal(err)
		}
		writeAll(t, h, stored, 333_333)
		got, err := h.Sum()
		if err != nil {
			t.Fatalf("plain %d: %v", v.plainSize, err)
		}
		if got != want {
			t.Errorf("plain %d enc=%v header=%v: SegmentHasher %s, want %s", v.plainSize, v.encrypted, v.header, Hex(got), v.ph)
		}
	}
}

// TestSegmentHasherResume: an upload interrupted after k segments resumes
// from the persisted digests and the stored offset of segment k; the result
// equals an uninterrupted run.
func TestSegmentHasherResume(t *testing.T) {
	const plain = 3*SegmentSize + 12345
	stored := testData(int(storedLen(plain, true, true)))
	segs := refStoredSegments(stored, plain, true, true)

	full, err := NewSegmentHasher(plain, true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, full, stored, 1<<20)
	want, err := full.Sum()
	if err != nil {
		t.Fatal(err)
	}

	// Interrupted halfway through segment 2: only segments 0 and 1 are done.
	first, _ := NewSegmentHasher(plain, true, true, nil)
	off := len(segs[0]) + len(segs[1])
	writeAll(t, first, stored[:off+1000], 4096)
	done := first.Digests()
	if len(done) != 2 {
		t.Fatalf("%d completed segments, want 2", len(done))
	}
	if _, err := first.Sum(); err == nil {
		t.Fatal("Sum of an incomplete part succeeded")
	}

	resumed, err := NewSegmentHasher(plain, true, true, done)
	if err != nil {
		t.Fatal(err)
	}
	if got := resumed.StoredOffset(); got != int64(off) {
		t.Fatalf("resume stored offset %d, want %d", got, off)
	}
	writeAll(t, resumed, stored[off:], 1<<20)
	got, err := resumed.Sum()
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("resumed ph %s, want %s", Hex(got), Hex(want))
	}
}

func TestSegmentHasherRejectsMisuse(t *testing.T) {
	if _, err := NewSegmentHasher(0, false, false, nil); err == nil {
		t.Error("zero-size part accepted (zero-byte files have no message)")
	}
	if _, err := NewSegmentHasher(SegmentSize, false, true, nil); err == nil {
		t.Error("header on an unencrypted part accepted")
	}
	if _, err := NewSegmentHasher(SegmentSize, false, false, make([][32]byte, 2)); err == nil {
		t.Error("more done digests than segments accepted")
	}
	h, _ := NewSegmentHasher(10, false, false, nil)
	if _, err := h.Write(make([]byte, 11)); !errors.Is(err, ErrPartOverflow) {
		t.Errorf("write past the part end: %v, want ErrPartOverflow", err)
	}
}
