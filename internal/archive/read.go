package archive

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"path"
	"reflect"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"golang.org/x/text/encoding/charmap"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/bodgit/sevenzip"
	rar "github.com/nwaples/rardecode/v2"
)

type Info struct {
	Format    string  `json:"format"`
	Volumes   Volumes `json:"volumes"`
	Encrypted bool    `json:"encrypted"`
	Needs     bool    `json:"needs_password"`
	Files     int64   `json:"entry_count"`
	Dirs      int64   `json:"dir_count"`
	Total     int64   `json:"total_uncompressed"`
}

type Entry struct {
	Name      string
	Modified  time.Time
	Size      int64
	Dir, Skip bool
	locked    bool
	packed    int64
	crc       uint32
	open      func() (zipStream, error)
}

func sanitize(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(name, "/") {
		return "", Invalid
	}
	var parts []string
	for _, s := range strings.Split(name, "/") {
		if s == "" || s == "." {
			continue
		}
		if s == ".." || len(s) > 1 && s[1] == ':' {
			return "", Invalid
		}
		s = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
				return '_'
			}
			return r
		}, s)
		if len(s) > caption.MaxNameLen {
			ext := path.Ext(s)
			if len(ext) > caption.MaxNameLen-utf8.UTFMax {
				ext = ""
			}
			stem := s[:caption.MaxNameLen-len(ext)]
			for !utf8.ValidString(stem) {
				stem = stem[:len(stem)-1]
			}
			s = stem + ext
		}
		if caption.ValidateName(s) != nil {
			return "", Invalid
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 || len(parts) > 64 {
		return "", Invalid
	}
	clean := strings.Join(parts, "/")
	if caption.ValidatePath("/"+clean) != nil {
		return "", Invalid
	}
	return clean, nil
}

func zipName(f *zip.File) string {
	if f.Flags&0x800 == 0 {
		name, _ := charmap.CodePage437.NewDecoder().String(f.Name)
		return name
	}
	return strings.ToValidUTF8(f.Name, "�")
}

type boundedAt struct {
	io.ReaderAt
	left int64
}

func (b *boundedAt) ReadAt(p []byte, o int64) (int, error) {
	if b.left >= 0 {
		if int64(len(p)) > b.left {
			return 0, Memory
		}
		b.left -= int64(len(p))
	}
	return b.ReaderAt.ReadAt(p, o)
}

type Visit func(Entry, io.Reader) error

// Walk validates the complete listing before Begin. A nil visitor only inspects.
func Walk(ctx context.Context, v Volumes, l config.ArchiveConfig, pw string, begin func(Info) error, visit Visit) (info Info, err error) {
	info.Volumes = v
	var stopped error // returned by begin or visit, not caused by the archive
	defer func() {
		if recover() != nil {
			err = Invalid
		}
		var re *sevenzip.ReadError
		var ae *Error
		switch {
		case err == nil:
			return
		case errors.Is(err, sevenzip.ErrHeaderLimit):
			err = Entries
		case errors.Is(err, Memory) || errors.Is(err, rar.ErrDictionaryTooLarge):
			err = Memory
		case errors.Is(err, Password) || errors.Is(err, rar.ErrArchiveEncrypted) || errors.Is(err, rar.ErrArchivedFileEncrypted) || errors.Is(err, rar.ErrBadPassword) || errors.As(err, &re) && re.Encrypted:
			info.Encrypted = true
			info.Needs = true
			err = Password
			if visit == nil && pw == "" {
				err = nil
			}
		case errors.As(err, &ae):
			err = ae
		case ctx.Err() != nil:
			err = context.Cause(ctx)
		case stopped != nil:
			err = stopped
		default:
			err = Invalid
		}
	}()
	var size int64
	for _, f := range v {
		if f.Size < 0 || f.Size > math.MaxInt64-size {
			return info, Invalid
		}
		size += f.Size
	}
	if l.MaxMemoryBytes <= 8<<20 {
		return info, Memory
	}
	budget := l.MaxMemoryBytes - (8 << 20)
	var sig [6]byte
	if _, err = v.ReadAt(sig[:], 0); err != nil {
		return info, Invalid
	}
	var list []Entry
	var rr *rar.ReadCloser
	var opts []rar.Option
	switch {
	case string(sig[:2]) == "PK":
		info.Format = "zip"
		source := &boundedAt{v, min(64<<20, budget/2)}
		z, e := zip.NewReader(source, size)
		if e != nil && !errors.Is(e, zip.ErrInsecurePath) {
			if errors.Is(e, zip.ErrFormat) {
				return info, nextSplit(v)
			}
			return info, e
		}
		if (int64(len(z.File))+1)/2 > l.MaxEntries {
			return info, Entries
		}
		source.left = -1
		for _, f := range z.File {
			locked := f.Flags&1 != 0
			info.Encrypted = info.Encrypted || locked
			if locked && pw != "" {
				if ctx.Err() != nil {
					return info, context.Cause(ctx)
				}
				r, e := openZip(f, pw)
				if e != nil {
					return info, e
				}
				r.Close()
			}
			mode := f.Mode()
			dir := mode.IsDir() || strings.HasSuffix(f.Name, "\\")
			if f.CompressedSize64 > uint64(size) {
				return info, Invalid
			}
			list = append(list, Entry{
				Name: zipName(f), locked: locked, Dir: dir, Skip: !mode.IsRegular() && !mode.IsDir(),
				Size: int64(f.UncompressedSize64), packed: int64(f.CompressedSize64),
				Modified: f.Modified, crc: f.CRC32,
				open: func() (zipStream, error) { return openZip(f, pw) },
			})
		}
	case bytes.Equal(sig[:], []byte("7z\xbc\xaf\x27\x1c")):
		info.Format = "7z"
		var busy <-chan time.Time
		if visit == nil {
			busy = time.After(sevenInspectWait)
		}
		select {
		case sevenSlot <- struct{}{}:
			defer func() { <-sevenSlot }()
		case <-ctx.Done():
			return info, context.Cause(ctx)
		case <-busy:
			return info, Busy
		}
		var start [32]byte
		if _, e := v.ReadAt(start[:], 0); e != nil {
			return info, nextSplit(v)
		}
		off, n := binary.LittleEndian.Uint64(start[12:]), binary.LittleEndian.Uint64(start[20:])
		if off > uint64(size-32) || n > uint64(size-32)-off {
			return info, nextSplit(v)
		}
		if n > uint64(budget/2) {
			return info, Memory
		}
		// Allow both file and directory quotas plus codec metadata. Also
		// bound allocations independently of unusually large configured quotas.
		sevenzip.MaxHeaderItems = min(uint64(l.MaxEntries)*2+64, uint64(budget/256), 1<<20)
		registerSeven(budget)
		z, e := sevenzip.NewReaderWithPassword(v, size, pw)
		if e != nil {
			return info, e
		}
		locked, e := sevenMetadata(z, budget)
		info.Encrypted = len(locked) > 0
		if e != nil {
			return info, e
		}
		packed := sevenPacked(z)
		for _, f := range z.File {
			mode := f.Mode()
			list = append(list, Entry{
				Name: f.Name, locked: locked[f.Stream], Dir: mode.IsDir(), Skip: !mode.IsRegular() && !mode.IsDir(),
				Size: int64(f.UncompressedSize), Modified: f.Modified, packed: packed[f.Stream], crc: f.CRC32,
				open: func() (zipStream, error) { r, e := f.Open(); return zipStream{ReadCloser: r, crc: f.CRC32 != 0}, e },
			})
		}
	case string(sig[:]) == "Rar!\x1a\x07":
		info.Format = "rar"
		opts = []rar.Option{rar.FileSystem(v), rar.MaxDictionarySize(budget)}
		if pw != "" {
			opts = append(opts, rar.Password(pw))
		}
		files, e := rar.List(v[0].Name, opts...)
		if e != nil {
			if pw != "" && errors.Is(e, rar.ErrBadHeaderCRC) {
				return info, Password
			}
			return info, e
		}
		// List exposes only the first block's packed size. Check the pinned
		// decoder's windows before opening any stream, including solid archives.
		solid := false
		for _, f := range files {
			solid = solid || f.Solid
			blocks := reflect.ValueOf(f).Elem().FieldByName("blocks").Elem().FieldByName("blocks")
			var packed int64
			for i := 0; i < blocks.Len(); i++ {
				h := blocks.Index(i).Elem()
				if h.FieldByName("winSize").Int() > budget {
					return info, Memory
				}
				n := h.FieldByName("PackedSize").Int()
				if n < 0 || n > size-packed {
					return info, Invalid
				}
				packed += n
			}
			f.PackedSize = packed
		}
		for _, f := range files {
			info.Encrypted = info.Encrypted || f.Encrypted || f.HeaderEncrypted
			packed := f.PackedSize
			if solid {
				packed = -1
			}
			if f.UnKnownSize {
				return info, Unsupported
			}
			list = append(list, Entry{
				Name: f.Name, locked: f.Encrypted, Dir: f.IsDir, Skip: f.LinkType != 0 || !f.IsDir && !f.Mode().IsRegular(),
				Size: f.UnPackedSize, Modified: f.ModificationTime, packed: packed,
			})
		}
	default:
		return info, Unsupported
	}
	for i := range list {
		a := &list[i]
		a.Name, err = sanitize(a.Name)
		if err != nil {
			return info, err
		}
		if a.Dir {
			if a.Size != 0 {
				return info, Invalid
			}
			info.Dirs++
		} else {
			info.Files++
			if a.Size < 0 || a.Size > l.MaxTotalBytes-info.Total {
				return info, Total
			}
			info.Total += a.Size
		}
		if info.Files > l.MaxEntries || info.Dirs > l.MaxEntries {
			return info, Entries
		}
	}
	info.Needs = info.Encrypted && pw == ""
	if visit == nil {
		return info, nil
	}
	if info.Needs {
		return info, Password
	}
	for _, a := range list {
		if !a.Skip && !a.Dir && a.Size > l.MaxDiskBytes {
			return info, Large
		}
	}
	if info.Format == "rar" {
		rr, err = rar.OpenReader(v[0].Name, opts...)
		if err != nil {
			return info, err
		}
		defer rr.Close()
	}
	if stopped = begin(info); stopped != nil {
		return info, stopped
	}
	var written int64
	for _, a := range list {
		if ctx.Err() != nil {
			return info, context.Cause(ctx)
		}
		if rr != nil {
			if _, err = rr.Next(); err != nil {
				return info, err
			}
		}
		if a.Dir || a.Skip {
			if stopped = visit(a, nil); stopped != nil {
				return info, stopped
			}
			continue
		}
		var stream zipStream
		if rr != nil {
			stream.ReadCloser = io.NopCloser(rr)
		} else {
			stream, err = a.open()
			if err != nil {
				return info, err
			}
		}
		r := &checked{ctx: ctx, stream: stream, entry: a, limits: l, total: &written, archive: size, locked: a.locked}
		stopped = visit(a, r)
		stream.Close()
		if stopped != nil {
			return info, stopped
		}
		if !r.done {
			return info, Invalid
		}
	}
	return info, nil
}

type checked struct {
	ctx          context.Context
	stream       zipStream
	entry        Entry
	limits       config.ArchiveConfig
	total        *int64
	archive, n   int64
	crc          uint32
	done, locked bool
}

func exceeds(n, packed, ratio int64) bool { return n >= 1<<20 && packed >= 0 && (n-1)/ratio >= packed }

func (r *checked) Read(b []byte) (count int, err error) {
	// Return decoder panics as read failures so the spool always releases its file.
	defer func() {
		if recover() != nil {
			count, err = 0, Invalid
		}
	}()
	if r.done {
		return 0, io.EOF
	}
	if r.ctx.Err() != nil {
		return 0, context.Cause(r.ctx)
	}
	n, e := r.stream.Read(b)
	if int64(n) > r.entry.Size-r.n {
		return 0, Invalid
	}
	if int64(n) > r.limits.MaxTotalBytes-*r.total {
		return 0, Total
	}
	r.n += int64(n)
	*r.total += int64(n)
	if exceeds(r.n, r.entry.packed, r.limits.MaxRatio) || r.entry.packed < 0 && exceeds(*r.total, r.archive, r.limits.MaxRatio) {
		return 0, Ratio
	}
	r.crc = crc32.Update(r.crc, crc32.IEEETable, b[:n])
	if e == io.EOF {
		if r.n != r.entry.Size || r.stream.crc && r.crc != r.entry.crc {
			e = Invalid
		} else if r.stream.verify != nil {
			if err := r.stream.verify(); err != nil {
				return 0, err
			}
		}
		r.done = e == io.EOF
	}
	if e != nil && e != io.EOF {
		if r.locked {
			return 0, Password
		}
		return 0, Invalid
	}
	return n, e
}
