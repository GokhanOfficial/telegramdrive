package crypto

import (
	"bytes"
	"math/rand"
	"testing"
)

func testPlain(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i % 251)
	}
	return p
}

func mustMasterKey(t *testing.T) MasterKey {
	t.Helper()
	mk, err := NewMasterKey()
	if err != nil {
		t.Fatalf("NewMasterKey: %v", err)
	}
	return mk
}

func encrypt(t *testing.T, mk MasterKey, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewEncryptWriter(&buf, mk)
	if err != nil {
		t.Fatalf("NewEncryptWriter: %v", err)
	}
	// Write in uneven chunks so block buffering across Write calls is exercised.
	for rest := plain; len(rest) > 0; {
		n := min(len(rest), 10007)
		if _, err := w.Write(rest[:n]); err != nil {
			t.Fatalf("Write: %v", err)
		}
		rest = rest[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return buf.Bytes()
}

// readRange performs a ranged read the way a caller would: StoredRange, clamp
// to the stored object size, slice, OpenBlocks.
func readRange(t *testing.T, mk MasterKey, stored []byte, off, n, total int64) ([]byte, error) {
	t.Helper()
	d, err := NewDecryptor(mk, stored[:HeaderSize])
	if err != nil {
		return nil, err
	}
	sOff, sLen := d.StoredRange(off, n)
	end := min(sOff+sLen, int64(len(stored)))
	return d.OpenBlocks(stored[sOff:end], off/BlockSize, off, n, total)
}

func TestRoundTripSizes(t *testing.T) {
	mk := mustMasterKey(t)
	for _, n := range []int{0, 1, 65535, 65536, 65537, 3*65536 + 7} {
		plain := testPlain(n)
		out := encrypt(t, mk, plain)
		if int64(len(out)) != StoredSize(int64(n)) {
			t.Fatalf("n=%d: stored len %d, StoredSize %d", n, len(out), StoredSize(int64(n)))
		}
		got, err := readRange(t, mk, out, 0, int64(n), int64(n))
		if err != nil {
			t.Fatalf("n=%d: decrypt: %v", n, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("n=%d: plaintext mismatch", n)
		}
	}
}

func TestEmptyFileFinalBlockAuthenticated(t *testing.T) {
	// An empty file still carries one sealed empty final block; corrupting it
	// must be detectable by opening block 0.
	mk := mustMasterKey(t)
	out := encrypt(t, mk, nil)
	d, err := NewDecryptor(mk, out[:HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.OpenBlocks(out[HeaderSize:], 0, 0, 0, 0); err != nil {
		t.Fatalf("intact empty block: %v", err)
	}
	out[HeaderSize] ^= 1
	if _, err := d.OpenBlocks(out[HeaderSize:], 0, 0, 0, 0); err == nil {
		t.Fatal("corrupted empty final block accepted")
	}
}

func TestStoredRangeOffsets(t *testing.T) {
	mk := mustMasterKey(t)
	out := encrypt(t, mk, testPlain(3*BlockSize))
	d, err := NewDecryptor(mk, out[:HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	const sb = BlockSize + TagSize
	cases := []struct{ off, n, wantOff, wantLen int64 }{
		{0, 1, HeaderSize, sb},
		{BlockSize - 1, 2, HeaderSize, 2 * sb},
		{BlockSize, BlockSize, HeaderSize + sb, sb},
		{2*BlockSize + 5, 1, HeaderSize + 2*sb, sb},
	}
	for _, c := range cases {
		gotOff, gotLen := d.StoredRange(c.off, c.n)
		if gotOff != c.wantOff || gotLen != c.wantLen {
			t.Errorf("StoredRange(%d,%d) = (%d,%d), want (%d,%d)", c.off, c.n, gotOff, gotLen, c.wantOff, c.wantLen)
		}
	}
}

func TestRandomRangeReads(t *testing.T) {
	mk := mustMasterKey(t)
	total := int64(1<<20 + 123)
	plain := testPlain(int(total))
	out := encrypt(t, mk, plain)
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 200; i++ {
		off := rng.Int63n(total)
		n := rng.Int63n(total-off) + 1
		if i%4 == 0 { // bias toward short reads, which hit block boundaries more often
			n = min(n, rng.Int63n(3*BlockSize)+1)
		}
		got, err := readRange(t, mk, out, off, n, total)
		if err != nil {
			t.Fatalf("range (%d,%d): %v", off, n, err)
		}
		if !bytes.Equal(got, plain[off:off+n]) {
			t.Fatalf("range (%d,%d): mismatch", off, n)
		}
	}
}

func TestTamperDetected(t *testing.T) {
	mk := mustMasterKey(t)
	total := int64(4 * BlockSize)
	out := encrypt(t, mk, testPlain(int(total)))
	out[HeaderSize+2*(BlockSize+TagSize)+100] ^= 0x40
	if _, err := readRange(t, mk, out, 2*BlockSize, 10, total); err == nil {
		t.Fatal("tampered block 2 accepted")
	}
	// Untouched blocks still decrypt.
	if _, err := readRange(t, mk, out, BlockSize, 10, total); err != nil {
		t.Fatalf("block 1 should be intact: %v", err)
	}
}

func TestOpenBlocksDoesNotReturnPartialPlaintextOnTamper(t *testing.T) {
	mk := mustMasterKey(t)
	total := int64(2 * BlockSize)
	out := encrypt(t, mk, testPlain(int(total)))
	// The first requested block authenticates, but the second one does not.
	out[HeaderSize+BlockSize+TagSize+10] ^= 1
	got, err := readRange(t, mk, out, 0, total, total)
	if err == nil {
		t.Fatal("tampered range accepted")
	}
	if len(got) != 0 {
		t.Fatalf("OpenBlocks returned %d bytes from a partially authenticated range", len(got))
	}
}

func TestTruncationDetected(t *testing.T) {
	mk := mustMasterKey(t)
	total := int64(3*BlockSize + 7)
	out := encrypt(t, mk, testPlain(int(total)))
	short := out[:len(out)-(7+TagSize)] // drop the final block entirely
	shortTotal := int64(3 * BlockSize)
	if int64(len(short)) != StoredSize(shortTotal) {
		t.Fatalf("test setup: short len %d != StoredSize %d", len(short), StoredSize(shortTotal))
	}
	if _, err := readRange(t, mk, short, 0, shortTotal, shortTotal); err == nil {
		t.Fatal("truncated stream accepted")
	}
	if _, err := readRange(t, mk, short, 2*BlockSize, 1, shortTotal); err == nil {
		t.Fatal("non-final block accepted as final")
	}
}

func TestExtensionDetected(t *testing.T) {
	// Claiming a larger plainTotal than was written means the real final block
	// is read as non-final, which must fail.
	mk := mustMasterKey(t)
	total := int64(2*BlockSize + 9)
	out := encrypt(t, mk, testPlain(int(total)))
	if _, err := readRange(t, mk, out, 2*BlockSize, 9, total+BlockSize); err == nil {
		t.Fatal("final block accepted as non-final")
	}
}

func TestBlockReorderDetected(t *testing.T) {
	mk := mustMasterKey(t)
	total := int64(3 * BlockSize)
	out := encrypt(t, mk, testPlain(int(total)))
	const sb = BlockSize + TagSize
	b0 := append([]byte(nil), out[HeaderSize:HeaderSize+sb]...)
	copy(out[HeaderSize:HeaderSize+sb], out[HeaderSize+sb:HeaderSize+2*sb])
	copy(out[HeaderSize+sb:HeaderSize+2*sb], b0)
	if _, err := readRange(t, mk, out, 0, 2*BlockSize, total); err == nil {
		t.Fatal("swapped blocks accepted")
	}
}

func TestCrossFileBlockSpliceDetected(t *testing.T) {
	// Same master key, two files: a block from file B must not open inside file A.
	mk := mustMasterKey(t)
	total := int64(2 * BlockSize)
	a := encrypt(t, mk, testPlain(int(total)))
	b := encrypt(t, mk, testPlain(int(total)))
	copy(a[HeaderSize:HeaderSize+BlockSize+TagSize], b[HeaderSize:HeaderSize+BlockSize+TagSize])
	if _, err := readRange(t, mk, a, 0, 1, total); err == nil {
		t.Fatal("block spliced from another file accepted")
	}
}

func TestWrongMasterKey(t *testing.T) {
	mk1, mk2 := mustMasterKey(t), mustMasterKey(t)
	out := encrypt(t, mk1, testPlain(100))
	if _, err := NewDecryptor(mk2, out[:HeaderSize]); err == nil {
		t.Fatal("header opened with wrong master key")
	}
}

func TestHeaderTamperDetected(t *testing.T) {
	mk := mustMasterKey(t)
	out := encrypt(t, mk, testPlain(100))
	for _, pos := range []int{0, 4, 5, 40} { // magic, version, wrap nonce, wrapped DEK
		h := append([]byte(nil), out[:HeaderSize]...)
		h[pos] ^= 1
		if _, err := NewDecryptor(mk, h); err == nil {
			t.Errorf("header edit at byte %d accepted", pos)
		}
	}
	if _, err := NewDecryptor(mk, out[:HeaderSize-1]); err == nil {
		t.Error("short header accepted")
	}
	// Editing the nonce prefix is caught when blocks are opened.
	h := append([]byte(nil), out...)
	h[HeaderSize-1] ^= 1
	if _, err := readRange(t, mk, h, 0, 100, 100); err == nil {
		t.Error("nonce prefix edit accepted")
	}
}

func TestOpenBlocksRejectsBadArguments(t *testing.T) {
	mk := mustMasterKey(t)
	total := int64(2*BlockSize + 1)
	out := encrypt(t, mk, testPlain(int(total)))
	d, err := NewDecryptor(mk, out[:HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	body := out[HeaderSize:]
	cases := []struct {
		name                 string
		stored               []byte
		first, off, n, total int64
	}{
		{"range past end", body, 0, 0, total + 1, total},
		{"negative offset", body, 0, -1, 1, total},
		{"wrong first block", body, 1, 0, 1, total},
		{"stored too short", body[:BlockSize], 0, 0, 1, total},
	}
	for _, c := range cases {
		if _, err := d.OpenBlocks(c.stored, c.first, c.off, c.n, c.total); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

func TestWriteAfterClose(t *testing.T) {
	var buf bytes.Buffer
	w, err := NewEncryptWriter(&buf, mustMasterKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("write after close accepted")
	}
}

func TestOpenBlocksHugeClaimRejectedWithoutAllocation(t *testing.T) {
	// A bogus (e.g. corrupted metadata) plainTotal/plainLen must be rejected by
	// the length check instead of allocating a buffer for the claimed range.
	mk := mustMasterKey(t)
	out := encrypt(t, mk, testPlain(100))
	d, err := NewDecryptor(mk, out[:HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	const huge = int64(1) << 50 // ~1 PiB; allocating it would panic or OOM
	if _, err := d.OpenBlocks(out[HeaderSize:], 0, 0, huge, huge); err == nil {
		t.Fatal("range far beyond stored data accepted")
	}
	tooBig := int64(1)<<53 + 1
	// Zero-length read: nothing but the size cap can reject it.
	if _, err := d.OpenBlocks(out[HeaderSize:], 0, 0, 0, tooBig); err == nil {
		t.Fatal("plainTotal above 2^53 accepted")
	}
}

func benchmarkBlocks(b *testing.B, open bool) {
	var key MasterKey
	header, err := NewFileHeader(key)
	if err != nil {
		b.Fatal(err)
	}
	enc, err := NewBlockEncrypter(key, header)
	if err != nil {
		b.Fatal(err)
	}
	dec, err := NewDecryptor(key, header)
	if err != nil {
		b.Fatal(err)
	}
	plain := testPlain(1 << 20)
	size := int64(len(plain))
	raw, err := enc.EncryptBlocks(nil, plain, 0, size)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(size)
	for b.Loop() {
		if open {
			_, err = dec.OpenBlocks(raw, 0, 0, size, size)
		} else {
			_, err = enc.EncryptBlocks(raw[:0], plain, 0, size)
		}
		if err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkEncryptBlocks(b *testing.B) { benchmarkBlocks(b, false) }
func BenchmarkOpenBlocks(b *testing.B)    { benchmarkBlocks(b, true) }
