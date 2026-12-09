package crypto

import (
	"bytes"
	"errors"
	"testing"
)

func mustHeader(t *testing.T, mk MasterKey) []byte {
	t.Helper()
	h, err := NewFileHeader(mk)
	if err != nil {
		t.Fatalf("NewFileHeader: %v", err)
	}
	if len(h) != HeaderSize {
		t.Fatalf("header is %d bytes, want %d", len(h), HeaderSize)
	}
	return h
}

func mustEncrypter(t *testing.T, mk MasterKey, header []byte) *BlockEncrypter {
	t.Helper()
	e, err := NewBlockEncrypter(mk, header)
	if err != nil {
		t.Fatalf("NewBlockEncrypter: %v", err)
	}
	return e
}

// TestEncryptBlocksIndependentRanges is the upload-pipeline shape: block
// ranges of one file sealed out of order (parts uploaded in parallel), each
// by its own encrypter built from the persisted header (a restart in
// between), concatenate to a stream that decrypts to the plaintext.
func TestEncryptBlocksIndependentRanges(t *testing.T) {
	mk := mustMasterKey(t)
	header := mustHeader(t, mk)
	const total = 5*BlockSize + 100
	plain := testPlain(total)

	// Ranges in blocks: [0,2), [2,5), [5,6) (short final block). Sealed in
	// reverse order, each with a fresh encrypter.
	ranges := [][2]int64{{0, 2}, {2, 5}, {5, 6}}
	sealed := make([][]byte, len(ranges))
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		from, to := r[0]*BlockSize, min(r[1]*BlockSize, total)
		out, err := mustEncrypter(t, mk, header).EncryptBlocks(nil, plain[from:to], r[0], total)
		if err != nil {
			t.Fatalf("EncryptBlocks blocks [%d,%d): %v", r[0], r[1], err)
		}
		sealed[i] = out
	}
	stored := append(append([]byte{}, header...), bytes.Join(sealed, nil)...)
	if int64(len(stored)) != StoredSize(total) {
		t.Fatalf("stored %d bytes, StoredSize %d", len(stored), StoredSize(total))
	}
	got, err := readRange(t, mk, stored, 0, total, total)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("plaintext mismatch")
	}

	// The same stream sealed in one call is byte-identical: block bytes
	// depend only on header, index and plaintext.
	whole, err := mustEncrypter(t, mk, header).EncryptBlocks(nil, plain, 0, total)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(whole, stored[HeaderSize:]) {
		t.Fatal("piecewise and whole-file encryption differ")
	}
}

// TestEncryptBlocksDeterministic: re-sending a range after a crash must
// produce exactly the bytes sent before, or a resumed part would mix two
// ciphertexts.
func TestEncryptBlocksDeterministic(t *testing.T) {
	mk := mustMasterKey(t)
	header := mustHeader(t, mk)
	const total = 4 * BlockSize
	plain := testPlain(total)
	a, err := mustEncrypter(t, mk, header).EncryptBlocks(nil, plain[BlockSize:], 1, total)
	if err != nil {
		t.Fatal(err)
	}
	b, err := mustEncrypter(t, mk, header).EncryptBlocks(nil, plain[BlockSize:], 1, total)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("re-encrypting the same block range gave different bytes")
	}
	// A different header (new DEK and prefix) must give different bytes.
	c, err := mustEncrypter(t, mk, mustHeader(t, mk)).EncryptBlocks(nil, plain[BlockSize:], 1, total)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, c) {
		t.Fatal("two file headers produced identical ciphertext")
	}
}

// TestEncryptBlocksFinalFlag: a file whose size is a multiple of BlockSize
// ends with a full final block; sealing it separately must still mark it
// final, and a stream claiming more data must not open.
func TestEncryptBlocksFinalFlag(t *testing.T) {
	mk := mustMasterKey(t)
	header := mustHeader(t, mk)
	e := mustEncrypter(t, mk, header)
	const total = 2 * BlockSize
	plain := testPlain(total)
	b0, err := e.EncryptBlocks(nil, plain[:BlockSize], 0, total)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := e.EncryptBlocks(nil, plain[BlockSize:], 1, total)
	if err != nil {
		t.Fatal(err)
	}
	stored := append(append(append([]byte{}, header...), b0...), b1...)
	if got, err := readRange(t, mk, stored, 0, total, total); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt: %v", err)
	}
	// Block 1 sealed as non-final (file claimed longer) fails as the last block.
	b1NotFinal, err := e.EncryptBlocks(nil, plain[BlockSize:], 1, total+1)
	if err != nil {
		t.Fatal(err)
	}
	bad := append(append(append([]byte{}, header...), b0...), b1NotFinal...)
	if _, err := readRange(t, mk, bad, BlockSize, BlockSize, total); !errors.Is(err, ErrAuth) {
		t.Fatalf("non-final last block: got %v, want ErrAuth", err)
	}
}

func TestEncryptBlocksEmptyFile(t *testing.T) {
	mk := mustMasterKey(t)
	header := mustHeader(t, mk)
	out, err := mustEncrypter(t, mk, header).EncryptBlocks(nil, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	stored := append(append([]byte{}, header...), out...)
	if int64(len(stored)) != StoredSize(0) {
		t.Fatalf("empty file stored %d bytes, want %d", len(stored), StoredSize(0))
	}
	if _, err := readRange(t, mk, stored, 0, 0, 0); err != nil {
		t.Fatalf("empty file: %v", err)
	}
}

func TestEncryptBlocksAppendsToDst(t *testing.T) {
	mk := mustMasterKey(t)
	header := mustHeader(t, mk)
	plain := testPlain(BlockSize + 3)
	out, err := mustEncrypter(t, mk, header).EncryptBlocks(append([]byte{}, header...), plain, 0, int64(len(plain)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out[:HeaderSize], header) {
		t.Fatal("dst prefix overwritten")
	}
	if got, err := readRange(t, mk, out, 0, int64(len(plain)), int64(len(plain))); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt: %v", err)
	}
}

func TestEncryptBlocksRejectsBadArguments(t *testing.T) {
	mk := mustMasterKey(t)
	e := mustEncrypter(t, mk, mustHeader(t, mk))
	const total = 3*BlockSize + 10
	full := testPlain(BlockSize)
	cases := []struct {
		name       string
		plain      []byte
		first      int64
		plainTotal int64
	}{
		{"partial block not at end", testPlain(BlockSize - 1), 0, total},
		{"block and a half not at end", testPlain(BlockSize + BlockSize/2), 0, total},
		{"runs past plainTotal", testPlain(2 * BlockSize), 2, total},
		{"short final block too long", testPlain(11), 3, total},
		{"negative first block", full, -1, total},
		{"first block past end", full, 4, total},
		{"empty range of non-empty file", nil, 1, total},
		{"negative plainTotal", nil, 0, -1},
		{"plainTotal too large", full, 0, maxPlainTotal + 1},
	}
	for _, c := range cases {
		if out, err := e.EncryptBlocks(nil, c.plain, c.first, c.plainTotal); err == nil {
			t.Errorf("%s: accepted, returned %d bytes", c.name, len(out))
		}
	}
}

func TestNewBlockEncrypterAuthenticatesHeader(t *testing.T) {
	mk := mustMasterKey(t)
	header := mustHeader(t, mk)
	if _, err := NewBlockEncrypter(mustMasterKey(t), header); !errors.Is(err, ErrAuth) {
		t.Fatalf("wrong master key: got %v, want ErrAuth", err)
	}
	bad := append([]byte{}, header...)
	bad[10] ^= 1
	if _, err := NewBlockEncrypter(mk, bad); !errors.Is(err, ErrAuth) {
		t.Fatalf("tampered header: got %v, want ErrAuth", err)
	}
	if _, err := NewBlockEncrypter(mk, header[:HeaderSize-1]); err == nil {
		t.Fatal("short header accepted")
	}
}

// TestEncryptWriterMatchesBlockEncrypter: the streaming writer is the block
// encrypter over its own header, so both produce the same bytes.
func TestEncryptWriterMatchesBlockEncrypter(t *testing.T) {
	mk := mustMasterKey(t)
	for _, n := range []int{0, 1, BlockSize, 3*BlockSize + 7} {
		plain := testPlain(n)
		stored := encrypt(t, mk, plain)
		header := stored[:HeaderSize]
		body, err := mustEncrypter(t, mk, header).EncryptBlocks(nil, plain, 0, int64(n))
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if !bytes.Equal(body, stored[HeaderSize:]) {
			t.Fatalf("n=%d: writer and EncryptBlocks differ", n)
		}
	}
}
