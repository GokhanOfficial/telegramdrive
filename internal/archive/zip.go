package archive

import (
	"archive/zip"
	"compress/flate"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/binary"
	"hash/crc32"
	"io"
	"path"
	"strings"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

func Add(w *zip.Writer, name string, mtime time.Time, r io.Reader) error {
	method := uint16(zip.Deflate)
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".heic", ".mp4", ".mkv", ".mov", ".webm", ".avi", ".m4v", ".mp3", ".m4a", ".aac", ".ogg", ".opus", ".flac", ".zip", ".rar", ".7z", ".gz", ".bz2", ".xz", ".zst", ".tgz", ".pdf", ".docx", ".xlsx", ".pptx", ".epub", ".apk":
		method = zip.Store
	}
	if r == nil {
		name += "/"
		method = zip.Store
	}
	dst, err := w.CreateHeader(&zip.FileHeader{Name: name, Modified: mtime, Method: method})
	if err == nil && r != nil {
		_, err = io.Copy(dst, r)
	}
	return err
}

type legacy struct {
	r       io.Reader
	a, b, c uint32
}

func (z *legacy) update(x byte) {
	z.a = z.a>>8 ^ crc32.IEEETable[byte(z.a)^x]
	z.b = (z.b+uint32(byte(z.a)))*134775813 + 1
	z.c = z.c>>8 ^ crc32.IEEETable[byte(z.c)^byte(z.b>>24)]
}

func (z *legacy) Read(b []byte) (int, error) {
	n, e := z.r.Read(b)
	for i := range b[:n] {
		v := z.c | 2
		b[i] ^= byte(v * (v ^ 1) >> 8)
		z.update(b[i])
	}
	return n, e
}

// WinZip AES uses a little-endian counter starting at one.
type counter struct {
	block cipher.Block
	n     uint64
	buf   [16]byte
	pos   int
}

func (c *counter) XORKeyStream(dst, src []byte) {
	for i, b := range src {
		if c.pos == 0 {
			c.n++
			var in [16]byte
			binary.LittleEndian.PutUint64(in[:], c.n)
			c.block.Encrypt(c.buf[:], in[:])
		}
		dst[i] = b ^ c.buf[c.pos]
		c.pos = (c.pos + 1) % 16
	}
}

type zipStream struct {
	io.ReadCloser
	verify func() error
	crc    bool
}

func openZip(f *zip.File, pw string) (zipStream, error) {
	var z zipStream
	raw, e := f.OpenRaw()
	if e != nil {
		return z, Invalid
	}
	r := raw
	method := f.Method
	z.crc = true
	if f.Flags&1 != 0 {
		if pw == "" {
			return z, Password
		}
		if method == 99 {
			var extra []byte
			for b := f.Extra; len(b) >= 4; {
				id, n := binary.LittleEndian.Uint16(b), int(binary.LittleEndian.Uint16(b[2:]))
				b = b[4:]
				if n > len(b) {
					return z, Invalid
				}
				if id == 0x9901 {
					extra = b[:n]
					break
				}
				b = b[n:]
			}
			if len(extra) != 7 || extra[4] < 1 || extra[4] > 3 {
				return z, Invalid
			}
			z.crc = binary.LittleEndian.Uint16(extra) == 1
			method = binary.LittleEndian.Uint16(extra[5:])
			n := 8 * (int(extra[4]) + 1)
			salt := make([]byte, n/2+2)
			if _, e = io.ReadFull(raw, salt); e != nil {
				return z, Invalid
			}
			key := pbkdf2.Key([]byte(pw), salt[:n/2], 1000, 2*n+2, sha1.New)
			if !hmac.Equal(key[2*n:], salt[n/2:]) {
				return z, Password
			}
			block, _ := aes.NewCipher(key[:n])
			mac := hmac.New(sha1.New, key[n:2*n])
			size := int64(f.CompressedSize64) - int64(len(salt)) - 10
			if size < 0 {
				return z, Invalid
			}
			ciphertext := io.TeeReader(io.LimitReader(raw, size), mac)
			r = &cipher.StreamReader{S: &counter{block: block}, R: ciphertext}
			z.verify = func() error {
				if _, e := io.Copy(io.Discard, ciphertext); e != nil {
					return Invalid
				}
				var auth [10]byte
				if _, e := io.ReadFull(raw, auth[:]); e != nil || !hmac.Equal(auth[:], mac.Sum(nil)[:10]) {
					return Invalid
				}
				return nil
			}
		} else {
			l := &legacy{raw, 0x12345678, 0x23456789, 0x34567890}
			for _, b := range []byte(pw) {
				l.update(b)
			}
			var h [12]byte
			check := byte(f.CRC32 >> 24)
			if f.Flags&8 != 0 {
				check = byte(f.ModifiedTime >> 8)
			}
			if _, e = io.ReadFull(l, h[:]); e != nil || h[11] != check {
				return z, Password
			}
			r = l
		}
	}
	switch method {
	case zip.Store:
		z.ReadCloser = io.NopCloser(r)
	case zip.Deflate:
		z.ReadCloser = flate.NewReader(r)
	default:
		return z, Unsupported
	}
	return z, nil
}
