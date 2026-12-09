package contenthash

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeebo/blake3"
)

var update = flag.Bool("update", false, "regenerate testdata/vectors.json")

const vectorsPath = "testdata/vectors.json"

// vectorSizes are the input sizes in the shared vectors file. The browser
// hasher reads the same file, so this list is part of the contract.
var vectorSizes = []int{0, 1, SegmentSize, SegmentSize + 1, 20000000}

type vector struct {
	Size     int      `json:"size"`
	Segments []string `json:"segments"`
	Sum      string   `json:"sum"`
}

func testData(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i % 251)
	}
	return p
}

// referenceVector computes the expected vector directly with blake3, without
// going through Hasher, so the test does not only check the code against itself.
func referenceVector(n int) vector {
	data := testData(n)
	v := vector{Size: n, Segments: []string{}}
	var concat []byte
	for off := 0; off < n; off += SegmentSize {
		end := min(off+SegmentSize, n)
		d := blake3.Sum256(data[off:end])
		v.Segments = append(v.Segments, hex.EncodeToString(d[:]))
		concat = append(concat, d[:]...)
	}
	s := blake3.Sum256(concat)
	v.Sum = hex.EncodeToString(s[:])
	return v
}

func hasherVector(t *testing.T, n int) vector {
	t.Helper()
	h := New()
	if _, err := h.Write(testData(n)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	v := vector{Size: n, Segments: []string{}}
	for _, s := range h.Segments() {
		v.Segments = append(v.Segments, Hex(s))
	}
	v.Sum = Hex(h.Sum())
	return v
}

func TestVectors(t *testing.T) {
	got := make([]vector, 0, len(vectorSizes))
	for _, n := range vectorSizes {
		got = append(got, hasherVector(t, n))
	}

	if *update {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(vectorsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorsPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	b, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read vectors (run with -update to generate): %v", err)
	}
	var want []vector
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}
	if len(want) != len(vectorSizes) {
		t.Fatalf("vectors file has %d entries, want %d", len(want), len(vectorSizes))
	}

	wantSegs := map[int]int{0: 0, 1: 1, SegmentSize: 1, SegmentSize + 1: 2, 20000000: 3}
	for i, n := range vectorSizes {
		w := want[i]
		if w.Size != n {
			t.Fatalf("vector %d: size %d, want %d", i, w.Size, n)
		}
		if len(w.Segments) != wantSegs[n] {
			t.Errorf("size %d: file has %d segments, want %d", n, len(w.Segments), wantSegs[n])
		}
		ref := referenceVector(n)
		if !equalVector(w, ref) {
			t.Errorf("size %d: vectors file does not match reference blake3 computation\nfile: %+v\nref:  %+v", n, w, ref)
		}
		if !equalVector(got[i], w) {
			t.Errorf("size %d: Hasher output does not match vectors file\ngot:  %+v\nwant: %+v", n, got[i], w)
		}
	}
}

func equalVector(a, b vector) bool {
	if a.Size != b.Size || a.Sum != b.Sum || len(a.Segments) != len(b.Segments) {
		return false
	}
	for i := range a.Segments {
		if a.Segments[i] != b.Segments[i] {
			return false
		}
	}
	return true
}

func TestChunkedWritesEqualSingleWrite(t *testing.T) {
	const n = 20000000
	data := testData(n)

	single := New()
	if _, err := single.Write(data); err != nil {
		t.Fatal(err)
	}

	rng := rand.New(rand.NewSource(42))
	chunked := New()
	for off := 0; off < n; {
		sz := 1 + rng.Intn(3<<20) // 1 .. 3 MiB
		end := min(off+sz, n)
		w, err := chunked.Write(data[off:end])
		if err != nil {
			t.Fatal(err)
		}
		if w != end-off {
			t.Fatalf("Write returned %d, want %d", w, end-off)
		}
		off = end
	}

	if chunked.Sum() != single.Sum() {
		t.Fatalf("chunked Sum %s != single Sum %s", Hex(chunked.Sum()), Hex(single.Sum()))
	}
	cs, ss := chunked.Segments(), single.Segments()
	if len(cs) != len(ss) {
		t.Fatalf("chunked has %d segments, single has %d", len(cs), len(ss))
	}
	for i := range cs {
		if cs[i] != ss[i] {
			t.Fatalf("segment %d differs", i)
		}
	}
}

func TestFromSegmentsMatchesSum(t *testing.T) {
	for _, n := range []int{0, 1, SegmentSize, SegmentSize + 1, 20000000} {
		h := New()
		if _, err := h.Write(testData(n)); err != nil {
			t.Fatal(err)
		}
		if got, want := FromSegments(h.Segments()), h.Sum(); got != want {
			t.Errorf("size %d: FromSegments %s != Sum %s", n, Hex(got), Hex(want))
		}
	}
}

func TestSumDoesNotFinalizeHasher(t *testing.T) {
	data := testData(SegmentSize + 100)
	h := New()
	if _, err := h.Write(data[:SegmentSize+10]); err != nil {
		t.Fatal(err)
	}
	_ = h.Sum()
	_ = h.Segments()
	if _, err := h.Write(data[SegmentSize+10:]); err != nil {
		t.Fatal(err)
	}
	ref := referenceVector(len(data))
	if Hex(h.Sum()) != ref.Sum {
		t.Fatalf("Sum after intermediate Sum/Segments = %s, want %s", Hex(h.Sum()), ref.Sum)
	}
}

func TestHexLowercase(t *testing.T) {
	var d [32]byte
	for i := range d {
		d[i] = 0xAB
	}
	want := "abababababababababababababababababababababababababababababababab"
	if got := Hex(d); got != want {
		t.Fatalf("Hex = %q, want %q", got, want)
	}
}
