package archive

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"reflect"
	"time"
	"unicode/utf16"

	"github.com/bodgit/sevenzip"
	"github.com/stangelandcl/ppmd"
	"github.com/ulikunitz/xz/lzma"
)

// sevenzip registers codecs globally. Serialize registration and use, including
// encoded headers, which are decompressed before NewReader returns. A slot
// instead of a mutex lets a waiter give up.
var sevenSlot = make(chan struct{}, 1)

// sevenInspectWait bounds how long an inspection, which somebody is looking
// at, waits behind an extraction, which may take hours.
var sevenInspectWait = 10 * time.Second

const (
	lz1       = "\x03\x01\x01"
	lz2       = "\x21"
	ppm       = "\x03\x04\x01"
	encrypted = "\x06\xf1\x07\x01"
)

func dictionary(method string, p []byte) (int64, error) {
	switch method {
	case lz2:
		if len(p) != 1 || p[0] > 40 {
			return 0, Invalid
		}
		return int64(2|p[0]&1) << (11 + p[0]/2), nil
	case lz1, ppm:
		if len(p) != 5 {
			return 0, Invalid
		}
		return max(4096, int64(binary.LittleEndian.Uint32(p[1:]))), nil
	}
	return 0, nil
}

type decoder struct {
	io.Reader
	io.Closer
}

func registerSeven(limit int64) {
	for _, method := range []string{lz1, lz2, ppm, encrypted} {
		sevenzip.RegisterDecompressor([]byte(method), func(p []byte, size uint64, in []io.ReadCloser) (io.ReadCloser, error) {
			if len(in) != 1 {
				return nil, Invalid
			}
			mem, e := dictionary(method, p)
			if e != nil {
				return nil, e
			}
			if mem > limit {
				return nil, Memory
			}
			r := in[0]
			var out io.Reader
			switch method {
			case lz1:
				h := binary.LittleEndian.AppendUint64(bytes.Clone(p), size)
				out, e = lzma.ReaderConfig{DictCap: int(mem)}.NewReader(io.MultiReader(bytes.NewReader(h), r))
			case lz2:
				out, e = lzma.Reader2Config{DictCap: int(mem)}.NewReader2(r)
			case ppm:
				pr, err := ppmd.NewH7zReader(r, int(p[0]), int(mem), int(size))
				out, e = &pr, err
			case encrypted:
				if len(p) < 2 {
					return nil, Invalid
				}
				s, v := int(p[0]>>7+p[1]>>4), int((p[0]>>6)&1+p[1]&15)
				if len(p) != 2+s+v {
					return nil, Invalid
				}
				a := &sevenAES{ReadCloser: r, input: bufio.NewReaderSize(r, 32<<10), power: p[0] & 63, salt: p[2 : 2+s]}
				copy(a.iv[:], p[2+s:])
				return a, nil
			}
			if e != nil {
				return nil, e
			}
			return decoder{out, r}, nil
		})
	}
}

// The pinned reader exposes file sizes but no coder metadata. Read only the
// properties, without unsafe, and fail closed on an incompatible layout.
func sevenMetadata(z *sevenzip.Reader, limit int64) (map[int]bool, error) {
	si := reflect.ValueOf(z).Elem().FieldByName("si")
	if si.IsNil() {
		return nil, nil
	}
	ui := si.Elem().FieldByName("unpackInfo")
	if ui.IsNil() {
		return nil, nil
	}
	folders := ui.Elem().FieldByName("folder")
	locked := map[int]bool{}
	for i := 0; i < folders.Len(); i++ {
		remaining := limit
		cs := folders.Index(i).Elem().FieldByName("coder")
		for j := 0; j < cs.Len(); j++ {
			c := cs.Index(j).Elem()
			id := string(c.FieldByName("id").Bytes())
			if id == encrypted {
				locked[i] = true
			}
			n, e := dictionary(id, c.FieldByName("properties").Bytes())
			if e != nil {
				return nil, e
			}
			remaining -= n
			if remaining < 0 {
				return nil, Memory
			}
		}
	}
	return locked, nil
}

// The upstream AES codec retains passwords in a process-wide LRU. This
// replacement derives the key per stream and never caches the password.
type sevenAES struct {
	io.ReadCloser
	input     *bufio.Reader
	power     byte
	salt      []byte
	iv, block [16]byte
	mode      cipher.BlockMode
	pending   []byte
}

func (a *sevenAES) Password(p string) error {
	if p == "" {
		return Password
	}
	seed := bytes.Clone(a.salt)
	for _, u := range utf16.Encode([]rune(p)) {
		seed = binary.LittleEndian.AppendUint16(seed, u)
	}
	var key [32]byte
	if a.power == 63 {
		copy(key[:], seed)
	} else {
		if a.power > 24 {
			return Unsupported
		}
		h := sha256.New()
		var count [8]byte
		for i := range uint64(1) << a.power {
			binary.LittleEndian.PutUint64(count[:], i)
			h.Write(seed)
			h.Write(count[:])
		}
		h.Sum(key[:0])
	}
	b, _ := aes.NewCipher(key[:])
	a.mode = cipher.NewCBCDecrypter(b, a.iv[:])
	return nil
}

func (a *sevenAES) Read(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if len(a.pending) == 0 {
			if _, e := io.ReadFull(a.input, a.block[:]); e != nil {
				return written, e
			}
			a.mode.CryptBlocks(a.block[:], a.block[:])
			a.pending = a.block[:]
		}
		n := copy(p, a.pending)
		a.pending = a.pending[n:]
		written += n
		p = p[n:]
	}
	return written, nil
}

// A folder shared by several files is solid. Otherwise its packed streams
// give us a per-file denominator, even with multiple filters.
func sevenPacked(z *sevenzip.Reader) map[int]int64 {
	out := map[int]int64{}
	counts := map[int]int{}
	for _, f := range z.File {
		if f.UncompressedSize != 0 {
			counts[f.Stream]++
		}
	}
	if len(counts) == 0 {
		return out
	}
	si := reflect.ValueOf(z).Elem().FieldByName("si").Elem()
	folders := si.FieldByName("unpackInfo").Elem().FieldByName("folder")
	sizes := si.FieldByName("packInfo").Elem().FieldByName("size")
	k := 0
	for i := 0; i < folders.Len(); i++ {
		for range folders.Index(i).Elem().FieldByName("packedStreams").Uint() {
			out[i] += int64(sizes.Index(k).Uint())
			k++
		}
		if counts[i] > 1 {
			out[i] = -1
		}
	}
	return out
}
