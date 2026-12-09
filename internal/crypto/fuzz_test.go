package crypto

import (
	"bytes"
	"testing"
)

func FuzzOpenBlocks(f *testing.F) {
	// These seeds target empty, short, and block-boundary streams, plus a
	// mutation in the stream header before block 1 is read.
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0), byte(0), []byte{})
	f.Add(uint32(1), uint32(0), uint32(1), uint32(0), byte(0), []byte{1})
	f.Add(uint32(BlockSize), uint32(0), uint32(BlockSize), uint32(0), byte(0), []byte{2})
	f.Add(uint32(BlockSize+1), uint32(BlockSize), uint32(1), uint32(0), byte(0), []byte{3})
	f.Add(uint32(2*BlockSize), uint32(BlockSize), uint32(32), uint32(HeaderSize), byte(1), []byte{4})

	f.Fuzz(func(t *testing.T, plainLen, offInput, lengthInput, flipAt uint32, flipMask byte, stored []byte) {
		var mk MasterKey
		for i := range mk {
			mk[i] = byte(31 - i)
		}

		const maxPlain = 3*BlockSize + 100
		plain := make([]byte, int(plainLen%maxPlain))
		for i := range plain {
			plain[i] = byte(i % 251)
		}
		var stream bytes.Buffer
		w, err := NewEncryptWriter(&stream, mk)
		if err != nil {
			t.Fatalf("NewEncryptWriter: %v", err)
		}
		if _, err := w.Write(plain); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		storedStream := stream.Bytes()

		// Select a non-empty window for non-empty plaintext so mutations in
		// its stored blocks must be authenticated. Empty files use their one
		// authenticated empty block and the valid (0,0) window.
		off, length := 0, 0
		if len(plain) > 0 {
			off = int(offInput % uint32(len(plain)))
			length = 1 + int(lengthInput%uint32(len(plain)-off))
		}
		openWindow := func(data []byte) ([]byte, error) {
			d, err := NewDecryptor(mk, data[:HeaderSize])
			if err != nil {
				return nil, err
			}
			storedOff, storedLen := d.StoredRange(int64(off), int64(length))
			end := min(storedOff+storedLen, int64(len(data)))
			return d.OpenBlocks(data[storedOff:end], int64(off/BlockSize), int64(off), int64(length), int64(len(plain)))
		}
		got, err := openWindow(storedStream)
		if err != nil {
			t.Fatalf("authentic OpenBlocks: %v", err)
		}
		if want := plain[off : off+length]; !bytes.Equal(got, want) {
			t.Fatalf("authentic range (%d,%d) returned %d bytes, want %d matching bytes", off, length, len(got), len(want))
		}

		if flipMask != 0 {
			modified := bytes.Clone(storedStream)
			flip := int(flipAt % uint32(len(modified)))
			modified[flip] ^= flipMask
			storedOff, storedLen := int64(HeaderSize), int64(0)
			if d, err := NewDecryptor(mk, storedStream[:HeaderSize]); err == nil {
				storedOff, storedLen = d.StoredRange(int64(off), int64(length))
			}
			inRead := flip < HeaderSize || int64(flip) >= storedOff && int64(flip) < storedOff+storedLen
			got, err := openWindow(modified)
			if inRead {
				if err == nil || len(got) != 0 {
					t.Fatalf("modified relevant byte %d: returned %d bytes, err=%v", flip, len(got), err)
				}
			} else {
				if err != nil {
					t.Fatalf("modification at unrelated byte %d broke range: %v", flip, err)
				}
				if want := plain[off : off+length]; !bytes.Equal(got, want) {
					t.Fatalf("unrelated modification at byte %d changed range (%d,%d)", flip, off, length)
				}
			}
		}

		// Treat fuzz-provided bytes as an arbitrary stored stream. Headers that
		// happen to authenticate are still fed to OpenBlocks with bounded,
		// input-derived range arguments; this path must never panic.
		if len(stored) >= HeaderSize {
			d, err := NewDecryptor(mk, stored[:HeaderSize])
			if err == nil {
				_, _ = d.OpenBlocks(stored[HeaderSize:], int64(off/BlockSize), int64(off), int64(length), int64(len(plain)))
			}
		}
	})
}
