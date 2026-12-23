// Package integration holds cross-package tests of the storage pipeline. It
// has no production code, so no production package imports another just
// for tests.
package integration

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/plan"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

const (
	acct    = tg.AccountID(1)
	channel = int64(1_000_123)
	seg     = int64(contenthash.SegmentSize)
)

func pattern(n int64) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7 + i/251)
	}
	return p
}

// upload sends stored as one document, its pieces in reverse order.
func upload(t *testing.T, ctx context.Context, st tg.Storage, name string, stored []byte) tg.MessageRef {
	t.Helper()
	id := st.NewUploadID()
	total := (len(stored) + tg.PieceSize - 1) / tg.PieceSize
	for i := total - 1; i >= 0; i-- {
		piece := stored[i*tg.PieceSize : min((i+1)*tg.PieceSize, len(stored))]
		if err := st.SavePiece(ctx, acct, id, i, total, piece); err != nil {
			t.Fatalf("%s: save piece %d/%d: %v", name, i, total, err)
		}
	}
	msg, err := st.SendDocument(ctx, acct, tg.Peer{ChannelID: channel}, id, total, name, "")
	if err != nil {
		t.Fatalf("%s: send: %v", name, err)
	}
	if msg.Size != int64(len(stored)) {
		t.Fatalf("%s: document size %d, want %d", name, msg.Size, len(stored))
	}
	return msg.Ref
}

// readStored reads [off, off+n) of a document with upload.getFile-style
// 1 MiB-aligned windows.
func readStored(t *testing.T, ctx context.Context, st tg.Storage, ref tg.MessageRef, off, n int64) []byte {
	t.Helper()
	start := off - off%tg.MaxReadLimit
	var buf []byte
	for w := start; w < off+n; w += tg.MaxReadLimit {
		data, err := st.ReadRange(ctx, acct, ref, w, tg.MaxReadLimit)
		if err != nil {
			t.Fatalf("read window %d of message %d: %v", w, ref.MessageID, err)
		}
		buf = append(buf, data...)
	}
	if int64(len(buf)) < off-start+n {
		t.Fatalf("message %d: read %d bytes from %d, need %d", ref.MessageID, len(buf), start, off-start+n)
	}
	return buf[off-start : off-start+n]
}

// TestEncryptedPartsIndependentlyUploadedReadBack is the upload pipeline in
// miniature: a file is planned into parts, each part is encrypted on its
// own (out of order, from the persisted header only) and uploaded; then
// plaintext ranges, including ones crossing part boundaries, are read back
// through the stored-offset mapping and decrypted.
func TestEncryptedPartsIndependentlyUploadedReadBack(t *testing.T) {
	ctx := context.Background()
	mk, err := crypto.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	// One segment per part keeps the file small while still splitting.
	segStored := crypto.StoredSize(seg) // part 1 with one segment, header included
	l := plan.Limits{BotMaxStored: segStored, PremiumMaxStored: segStored, SplitPartStored: segStored}
	size := 2*seg + 3*crypto.BlockSize + 1234
	parts, err := plan.Plan(size, true, false, l)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 {
		t.Fatalf("planned %d parts, want 3", len(parts))
	}
	plain := pattern(size)
	header, err := crypto.NewFileHeader(mk)
	if err != nil {
		t.Fatal(err)
	}

	st := fake.New(fake.Options{})
	refs := map[int]tg.MessageRef{}
	for _, i := range []int{2, 0, 1} {
		p := parts[i]
		// A fresh encrypter per part: as after a restart, only the header
		// (persisted with the upload session) is shared.
		enc, err := crypto.NewBlockEncrypter(mk, header)
		if err != nil {
			t.Fatal(err)
		}
		var stored []byte
		if p.No == 1 {
			stored = append(stored, header...)
		}
		stored, err = enc.EncryptBlocks(stored, plain[p.PlainOffset:p.PlainOffset+p.PlainSize], p.PlainOffset/crypto.BlockSize, size)
		if err != nil {
			t.Fatalf("part %d: %v", p.No, err)
		}
		if int64(len(stored)) != p.StoredSize {
			t.Fatalf("part %d: stored %d bytes, plan says %d", p.No, len(stored), p.StoredSize)
		}

		// ph over the real ciphertext: SegmentHasher's boundaries must be
		// those of segments encrypted one at a time.
		h, err := contenthash.NewSegmentHasher(p.PlainSize, true, p.No == 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Write(stored); err != nil {
			t.Fatal(err)
		}
		gotPH, err := h.Sum()
		if err != nil {
			t.Fatal(err)
		}
		var digests [][32]byte
		for off := int64(0); off < p.PlainSize; off += seg {
			n := min(seg, p.PlainSize-off)
			var s []byte
			if p.No == 1 && off == 0 {
				s = append(s, header...)
			}
			abs := p.PlainOffset + off
			s, err = enc.EncryptBlocks(s, plain[abs:abs+n], abs/crypto.BlockSize, size)
			if err != nil {
				t.Fatal(err)
			}
			digests = append(digests, blake3.Sum256(s))
		}
		if want := contenthash.PartHash(digests); gotPH != want {
			t.Fatalf("part %d: ph %x, want %x", p.No, gotPH, want)
		}

		refs[p.No] = upload(t, ctx, st, fmt.Sprintf("f.p%02d", p.No), stored)
	}

	dec, err := crypto.NewDecryptor(mk, readStored(t, ctx, st, refs[1], 0, crypto.HeaderSize))
	if err != nil {
		t.Fatal(err)
	}
	streamEnd := crypto.StoredSize(size)
	read := func(off, n int64) []byte {
		t.Helper()
		const block = crypto.BlockSize + crypto.TagSize
		start := crypto.HeaderSize + off/crypto.BlockSize*block
		end := min(crypto.HeaderSize+((off+n-1)/crypto.BlockSize+1)*block, streamEnd)
		var stored []byte
		for _, p := range parts {
			from, to := max(start, p.StoredOffset), min(end, p.StoredOffset+p.StoredSize)
			if from < to {
				stored = append(stored, readStored(t, ctx, st, refs[p.No], from-p.StoredOffset, to-from)...)
			}
		}
		got, err := dec.OpenBlocks(stored, off/crypto.BlockSize, off, n, size)
		if err != nil {
			t.Fatalf("range [%d,+%d): %v", off, n, err)
		}
		return got
	}

	ranges := [][2]int64{
		{0, size},                     // everything
		{0, 1},                        // first byte
		{size - 1, 1},                 // last byte (short final block)
		{seg - 100, 200},              // across parts 1 and 2
		{seg - 5, seg + 10},           // across both boundaries
		{2*seg - crypto.BlockSize, 1}, // last block of part 2
		{2 * seg, crypto.BlockSize},   // first block of part 3
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20 {
		off := rng.Int64N(size)
		ranges = append(ranges, [2]int64{off, 1 + rng.Int64N(min(size-off, 3*tg.MaxReadLimit))})
	}
	for _, r := range ranges {
		if got := read(r[0], r[1]); !bytes.Equal(got, plain[r[0]:r[0]+r[1]]) {
			t.Fatalf("range [%d,+%d): plaintext mismatch", r[0], r[1])
		}
	}
}
