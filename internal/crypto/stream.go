package crypto

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/chacha20poly1305"
)

// Stream format
//
// A stored file is a header followed by a body of sealed blocks:
//
//	header (HeaderSize = 93 bytes):
//	  magic "TGDE" (4) ‖ version 1 (1) ‖ wrap nonce (24) ‖
//	  wrapped DEK = XChaCha20-Poly1305(masterKey, wrapNonce, DEK, aad = magic‖version) (32+16) ‖
//	  nonce prefix (16)
//	body: blocks 0..N-1, block i at stored offset HeaderSize + i*(BlockSize+TagSize):
//	  XChaCha20-Poly1305(DEK, prefix ‖ uint64be(i), plaintext_i, aad = {final})
//
// Every block holds BlockSize plaintext bytes except the last, which holds
// 1..BlockSize bytes (0 for an empty file, which still has one block). The
// last block is sealed with AAD {1}, every other block with AAD {0}; this
// detects truncation and extension at block granularity. The block index in
// the nonce detects reordering, and the per-file random DEK detects splicing
// blocks between files.
const (
	BlockSize  = 65536
	TagSize    = chacha20poly1305.Overhead
	HeaderSize = 4 + 1 + chacha20poly1305.NonceSizeX + KeySize + TagSize + noncePrefixSize

	storedBlockSize = BlockSize + TagSize
	// maxPlainTotal bounds plainTotal in OpenBlocks; it keeps every offset and
	// size computation (numBlocks, StoredSize, block offsets) far from int64
	// overflow.
	maxPlainTotal   = 1 << 53
	noncePrefixSize = 16
	streamVersion   = 1
)

const magic = "TGDE" // 4 bytes, counted literally in HeaderSize

var headerAAD = []byte{'T', 'G', 'D', 'E', streamVersion}

// ErrAuth is returned when a header or block fails authentication.
var ErrAuth = errors.New("crypto: authentication failed")

// numBlocks returns the number of blocks for plain bytes (at least 1).
func numBlocks(plain int64) int64 {
	if plain <= 0 {
		return 1
	}
	return (plain + BlockSize - 1) / BlockSize
}

// StoredSize returns the stored (encrypted) size of a plaintext of plain bytes:
// HeaderSize + plain + max(1, ceil(plain/BlockSize))*TagSize.
func StoredSize(plain int64) int64 {
	return int64(HeaderSize) + plain + numBlocks(plain)*TagSize
}

type blockNonce [chacha20poly1305.NonceSizeX]byte

func (n *blockNonce) set(prefix *[noncePrefixSize]byte, index int64) []byte {
	copy(n[:], prefix[:])
	binary.BigEndian.PutUint64(n[noncePrefixSize:], uint64(index))
	return n[:]
}

var aadFinal = []byte{1}
var aadNonFinal = []byte{0}

func finalAAD(final bool) []byte {
	if final {
		return aadFinal
	}
	return aadNonFinal
}

// NewFileHeader returns a fresh header (HeaderSize bytes) for a new file: a
// random DEK wrapped under mk and a random nonce prefix. The header is the
// file's only key material; persist it (e.g. with the upload session) to
// keep encrypting the same file after a restart.
func NewFileHeader(mk MasterKey) ([]byte, error) {
	var dek [KeySize]byte
	if _, err := rand.Read(dek[:]); err != nil {
		return nil, fmt.Errorf("crypto: generate DEK: %w", err)
	}
	defer clear(dek[:])
	var wrapNonce [chacha20poly1305.NonceSizeX]byte
	if _, err := rand.Read(wrapNonce[:]); err != nil {
		return nil, fmt.Errorf("crypto: generate wrap nonce: %w", err)
	}
	var prefix [noncePrefixSize]byte
	if _, err := rand.Read(prefix[:]); err != nil {
		return nil, fmt.Errorf("crypto: generate nonce prefix: %w", err)
	}
	mkAEAD, err := chacha20poly1305.NewX(mk[:])
	if err != nil {
		return nil, err
	}
	header := make([]byte, 0, HeaderSize)
	header = append(header, headerAAD...)
	header = append(header, wrapNonce[:]...)
	header = mkAEAD.Seal(header, wrapNonce[:], dek[:], headerAAD)
	header = append(header, prefix[:]...)
	return header, nil
}

// fileKey is the per-file AEAD and nonce prefix unwrapped from a header.
type fileKey struct {
	aead   cipher.AEAD
	prefix [noncePrefixSize]byte
}

// openHeader authenticates header (exactly HeaderSize bytes) with mk and
// unwraps the file's DEK. A wrong master key or any edit to magic, version,
// wrap nonce or wrapped DEK returns ErrAuth. The nonce prefix is not covered
// by the header tag; an edit to it makes every block fail to open.
func openHeader(mk MasterKey, header []byte) (fileKey, error) {
	if len(header) != HeaderSize {
		return fileKey{}, fmt.Errorf("crypto: header must be %d bytes, got %d", HeaderSize, len(header))
	}
	mkAEAD, err := chacha20poly1305.NewX(mk[:])
	if err != nil {
		return fileKey{}, err
	}
	p := len(headerAAD)
	wrapNonce := header[p : p+chacha20poly1305.NonceSizeX]
	p += chacha20poly1305.NonceSizeX
	wrapped := header[p : p+KeySize+TagSize]
	p += KeySize + TagSize
	// The magic and version are passed from the header itself as AAD, so an
	// edited magic/version fails authentication rather than being parsed.
	dek, err := mkAEAD.Open(nil, wrapNonce, wrapped, header[:len(headerAAD)])
	if err != nil {
		return fileKey{}, ErrAuth
	}
	defer clear(dek)
	var k fileKey
	copy(k.prefix[:], header[p:])
	if k.aead, err = chacha20poly1305.NewX(dek); err != nil {
		return fileKey{}, err
	}
	return k, nil
}

// seal appends block index's ciphertext to dst.
func (k *fileKey) seal(nonce *blockNonce, dst []byte, index int64, plain []byte, final bool) []byte {
	return k.aead.Seal(dst, nonce.set(&k.prefix, index), plain, finalAAD(final))
}

// BlockEncrypter seals blocks of one file. Its output depends only on the
// header, the block index and the plaintext, so any block range can be
// sealed independently, in any order, by any process holding the header,
// and re-sealing a range reproduces the same bytes. It is safe for
// concurrent use.
type BlockEncrypter struct{ k fileKey }

// NewBlockEncrypter authenticates header (from NewFileHeader) with mk and
// returns an encrypter for that file. A wrong key or edited header fails
// with ErrAuth.
func NewBlockEncrypter(mk MasterKey, header []byte) (*BlockEncrypter, error) {
	k, err := openHeader(mk, header)
	if err != nil {
		return nil, err
	}
	return &BlockEncrypter{k: k}, nil
}

// EncryptBlocks seals plain as consecutive blocks starting at block index
// firstBlock of a file of plainTotal plaintext bytes, appends the sealed
// blocks to dst and returns the extended slice. The header is not written.
//
// plain must start at plaintext offset firstBlock*BlockSize and hold a
// whole number of blocks, except when it ends exactly at plainTotal: then
// the last block may be short. An empty file (plainTotal == 0) is the single
// empty block 0. The block with index numBlocks(plainTotal)-1 is sealed as
// final, so plainTotal must be the real file size.
func (e *BlockEncrypter) EncryptBlocks(dst, plain []byte, firstBlock, plainTotal int64) ([]byte, error) {
	if plainTotal < 0 || plainTotal > maxPlainTotal {
		return nil, fmt.Errorf("crypto: plaintext size %d out of range [0,%d]", plainTotal, int64(maxPlainTotal))
	}
	finalBlock := numBlocks(plainTotal) - 1
	if firstBlock < 0 || firstBlock > finalBlock {
		return nil, fmt.Errorf("crypto: first block %d outside blocks 0..%d", firstBlock, finalBlock)
	}
	start := firstBlock * BlockSize
	end := start + int64(len(plain))
	switch {
	case end > plainTotal:
		return nil, fmt.Errorf("crypto: blocks from %d with %d bytes run past plaintext size %d", firstBlock, len(plain), plainTotal)
	case len(plain) == 0 && plainTotal > 0:
		return nil, errors.New("crypto: no blocks to encrypt")
	case end < plainTotal && len(plain)%BlockSize != 0:
		return nil, fmt.Errorf("crypto: %d bytes ending before the last block are not whole blocks", len(plain))
	}
	var nonce blockNonce
	i := firstBlock
	for {
		n := min(len(plain), BlockSize)
		dst = e.k.seal(&nonce, dst, i, plain[:n], i == finalBlock)
		plain = plain[n:]
		i++
		if len(plain) == 0 {
			return dst, nil
		}
	}
}

type encryptWriter struct {
	dst    io.Writer
	enc    *BlockEncrypter
	buf    []byte // pending plaintext, at most BlockSize bytes
	out    []byte // scratch for sealed blocks
	nonce  blockNonce
	index  int64
	err    error // sticky
	closed bool
}

// NewEncryptWriter writes a fresh header (NewFileHeader) to dst immediately
// and returns a writer that seals plaintext into blocks with that header's
// BlockEncrypter. Close must be called to seal the final block; it does not
// close dst.
func NewEncryptWriter(dst io.Writer, mk MasterKey) (io.WriteCloser, error) {
	header, err := NewFileHeader(mk)
	if err != nil {
		return nil, err
	}
	enc, err := NewBlockEncrypter(mk, header)
	if err != nil {
		return nil, err
	}
	if _, err := dst.Write(header); err != nil {
		return nil, fmt.Errorf("crypto: write header: %w", err)
	}
	return &encryptWriter{dst: dst, enc: enc, buf: make([]byte, 0, BlockSize), out: make([]byte, 0, storedBlockSize)}, nil
}

func (w *encryptWriter) sealBlock(final bool) error {
	w.out = w.enc.k.seal(&w.nonce, w.out[:0], w.index, w.buf, final)
	w.buf = w.buf[:0]
	w.index++
	if _, err := w.dst.Write(w.out); err != nil {
		return fmt.Errorf("crypto: write block: %w", err)
	}
	return nil
}

// Write buffers p and seals every full block that is known not to be the last
// one. A full block is held back until more data arrives or Close is called,
// because only then is it known whether it is final. (Callers that know the
// file size up front should use BlockEncrypter, which has no such delay.)
func (w *encryptWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("crypto: write on closed encrypt writer")
	}
	if w.err != nil {
		return 0, w.err
	}
	n := 0
	for len(p) > 0 {
		if len(w.buf) == BlockSize {
			if err := w.sealBlock(false); err != nil {
				w.err = err
				return n, err
			}
		}
		c := copy(w.buf[len(w.buf):BlockSize], p)
		w.buf = w.buf[:len(w.buf)+c]
		p = p[c:]
		n += c
	}
	return n, nil
}

// Close seals the buffered data (possibly empty) as the final block.
func (w *encryptWriter) Close() error {
	if w.closed {
		return w.err
	}
	w.closed = true
	if w.err != nil {
		return w.err
	}
	w.err = w.sealBlock(true)
	clear(w.buf[:cap(w.buf)])
	return w.err
}

// Decryptor opens blocks of one stored file. It is safe for concurrent use.
type Decryptor struct{ k fileKey }

// NewDecryptor authenticates header (exactly HeaderSize bytes: the first
// HeaderSize bytes of the stored stream) with mk and unwraps the file's DEK.
// A wrong master key or any edit to magic, version, wrap nonce or wrapped DEK
// returns an error. The nonce prefix is not covered by the header tag; an edit
// to it makes every block fail to open.
func NewDecryptor(mk MasterKey, header []byte) (*Decryptor, error) {
	k, err := openHeader(mk, header)
	if err != nil {
		return nil, err
	}
	return &Decryptor{k: k}, nil
}

// StoredRange returns the block-aligned body range of the stored stream that
// covers plaintext [plainOff, plainOff+plainLen).
//
// storedOff is an absolute offset in the stored stream (it accounts for the
// header) and is the start of block plainOff/BlockSize; the range never
// includes header bytes, since the header is read separately for
// NewDecryptor. storedLen assumes every covered block is full: when the range
// reaches the last block, the caller must clamp storedOff+storedLen to
// StoredSize(plainTotal). With plainLen == 0 the range is the single block
// containing plainOff (used to authenticate the empty block of an empty file).
//
// Preconditions (not checked here; OpenBlocks enforces them): 0 <= plainOff,
// 0 <= plainLen, plainOff+plainLen <= plainTotal. Callers must validate the
// requested range before using the result to slice or fetch stored data.
func (d *Decryptor) StoredRange(plainOff, plainLen int64) (storedOff, storedLen int64) {
	first := plainOff / BlockSize
	last := first
	if plainLen > 0 {
		last = (plainOff + plainLen - 1) / BlockSize
	}
	return int64(HeaderSize) + first*storedBlockSize, (last - first + 1) * storedBlockSize
}

// OpenBlocks authenticates and decrypts the blocks covering plaintext
// [plainOff, plainOff+plainLen) of a file whose total plaintext size is
// plainTotal, and returns exactly those plaintext bytes.
//
// stored must start at the first byte of block firstBlock (the storedOff from
// StoredRange, header excluded) and must contain every covered block; trailing
// bytes beyond the last covered block are ignored. firstBlock must equal
// plainOff/BlockSize. The block with index numBlocks(plainTotal)-1 must carry
// the final flag and every other block must not, so a wrong plainTotal or a
// truncated/extended stream is reported as an authentication error whenever
// the read touches the last real or claimed block.
//
// A zero-length read of a non-empty file returns an empty slice and inspects
// nothing. For an empty file (plainTotal == 0) OpenBlocks authenticates the
// single empty final block, so stored must contain it.
//
// No plaintext is returned unless every covered block authenticated.
func (d *Decryptor) OpenBlocks(stored []byte, firstBlock int64, plainOff, plainLen, plainTotal int64) ([]byte, error) {
	var scratch BlockBuffer
	return d.OpenBlocksInto(&scratch, stored, firstBlock, plainOff, plainLen, plainTotal)
}

// BlockBuffer holds reusable decryption scratch for one reader. Its zero
// value is ready for use. It must not be shared by concurrent reads.
type BlockBuffer struct {
	nonce blockNonce
	plain []byte
}

// Clear wipes the full backing capacity of any buffered plaintext and nonce.
func (b *BlockBuffer) Clear() {
	clear(b.plain[:cap(b.plain)])
	b.plain = nil
	clear(b.nonce[:])
}

// OpenBlocksInto is OpenBlocks with reusable storage. The returned bytes
// are valid only until the next use of scratch.
func (d *Decryptor) OpenBlocksInto(scratch *BlockBuffer, stored []byte, firstBlock, plainOff, plainLen, plainTotal int64) ([]byte, error) {
	if plainTotal < 0 || plainTotal > maxPlainTotal {
		return nil, fmt.Errorf("crypto: plaintext size %d out of range [0,%d]", plainTotal, int64(maxPlainTotal))
	}
	if plainOff < 0 || plainLen < 0 || plainOff > plainTotal || plainLen > plainTotal-plainOff {
		return nil, fmt.Errorf("crypto: range [%d,+%d) outside plaintext of %d bytes", plainOff, plainLen, plainTotal)
	}
	if firstBlock != plainOff/BlockSize {
		return nil, fmt.Errorf("crypto: firstBlock %d does not contain offset %d", firstBlock, plainOff)
	}
	if plainLen == 0 && plainTotal > 0 {
		return []byte{}, nil
	}
	lastBlock := firstBlock
	if plainLen > 0 {
		lastBlock = (plainOff + plainLen - 1) / BlockSize
	}
	finalBlock := numBlocks(plainTotal) - 1

	// Check that stored holds every covered block before allocating anything,
	// so a bogus range or plainTotal cannot trigger a huge allocation.
	lastPtLen := min(int64(BlockSize), plainTotal-lastBlock*BlockSize)
	if need := (lastBlock-firstBlock)*storedBlockSize + lastPtLen + TagSize; int64(len(stored)) < need {
		return nil, fmt.Errorf("crypto: stored data has %d bytes, blocks %d..%d need %d", len(stored), firstBlock, lastBlock, need)
	}

	capacity := (lastBlock - firstBlock + 1) * BlockSize
	if int64(cap(scratch.plain)) < capacity {
		scratch.plain = make([]byte, 0, capacity)
	}
	plain := scratch.plain[:0]
	for i := firstBlock; i <= lastBlock; i++ {
		ctLen := min(int64(BlockSize), plainTotal-i*BlockSize) + TagSize
		out, err := d.k.aead.Open(plain, scratch.nonce.set(&d.k.prefix, i), stored[:ctLen], finalAAD(i == finalBlock))
		if err != nil {
			clear(plain[:cap(plain)])
			return nil, fmt.Errorf("%w: block %d", ErrAuth, i)
		}
		plain = out
		stored = stored[ctLen:]
	}
	start := plainOff - firstBlock*BlockSize
	return plain[start : start+plainLen : start+plainLen], nil
}
