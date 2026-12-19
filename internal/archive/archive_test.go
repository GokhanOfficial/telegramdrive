package archive

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
)

var limits = config.ArchiveConfig{MaxEntries: 10, MaxMemoryBytes: 64 << 20, MaxDiskBytes: 4 << 20, MaxTotalBytes: 8 << 20, MaxRatio: 10}

func volumes(name string, b []byte) Volumes {
	return Volumes{{"1", name, int64(len(b)), bytes.NewReader(b)}}
}

func run(t *testing.T, v Volumes, l config.ArchiveConfig, pw string) (Info, error) {
	return Walk(t.Context(), v, l, pw, func(Info) error { return nil }, func(a Entry, r io.Reader) error {
		if r == nil {
			return nil
		}
		_, err := io.Copy(io.Discard, r)
		return err
	})
}

func TestEncryptedFormats(t *testing.T) {
	for _, name := range []string{"aes.zip", "legacy.zip", "plain.7z", "locked.7z", "hidden.rar"} {
		t.Run(name, func(t *testing.T) {
			b, e := os.ReadFile("testdata/" + name)
			if e != nil {
				t.Fatal(e)
			}
			v := volumes(name, b)
			pw := "fixture"
			if name != "plain.7z" {
				info, e := Walk(t.Context(), v, limits, "", nil, nil)
				if e != nil || !info.Needs {
					t.Fatalf("inspect %+v %v", info, e)
				}
				if _, e = run(t, v, limits, "bad"); !errors.Is(e, Password) {
					t.Fatalf("wrong password: %v", e)
				}
			} else {
				pw = ""
			}
			var out bytes.Buffer
			info, e := Walk(t.Context(), v, limits, pw, func(Info) error { return nil }, func(a Entry, r io.Reader) error { _, e := io.Copy(&out, r); return e })
			if e != nil || out.String() != "archive fixture\n" || info.Files != 1 {
				t.Fatalf("extract %+v %q %v", info, out.String(), e)
			}
			if name == "aes.zip" {
				b[bytes.Index(b, []byte("PK\x01\x02"))-1] ^= 1
				if _, e = run(t, v, limits, pw); e == nil {
					t.Fatal("modified auth code accepted")
				}
			}
		})
	}
}

func makeZip(t *testing.T, name string, n, size int) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for range n {
		if e := Add(z, name, time.Time{}, strings.NewReader(strings.Repeat("x", size))); e != nil {
			t.Fatal(e)
		}
	}
	if e := z.Close(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}

func TestBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		n, size int
		want    error
	}{{"../bad", 1, 1, Invalid}, {"/bad", 1, 1, Invalid}, {"C:\\bad", 1, 1, Invalid}, {strings.Repeat("a/", 64) + "b", 1, 1, Invalid}, {"many", 11, 1, Entries}, {"bomb", 1, 1 << 20, Ratio}, {"large", 1, 100, Large}, {"total", 2, 100, Total}} {
		t.Run(tc.name, func(t *testing.T) {
			l := limits
			switch tc.want {
			case Large:
				l.MaxDiskBytes = 99
			case Total:
				l.MaxTotalBytes = 199

			}
			_, e := run(t, volumes("a.zip", makeZip(t, tc.name, tc.n, tc.size)), l, "")
			if !errors.Is(e, tc.want) {
				t.Fatalf("got %v want %v", e, tc.want)
			}
		})
	}
	if _, e := run(t, volumes("a.zip", makeZip(t, "small", 1, 1<<19)), limits, ""); e != nil {
		t.Fatal(e)
	}
}

func TestSplit(t *testing.T) {
	for _, ext := range []string{"zip", "7z"} {
		b := makeZip(t, "sample", 1, 10)
		if ext == "7z" {
			var e error
			b, e = os.ReadFile("testdata/plain.7z")
			if e != nil {
				t.Fatal(e)
			}
		}
		name := "a." + ext + ".00"
		v := Volumes{{"2", name + "2", int64(len(b) - 23), bytes.NewReader(b[23:])}, {"1", name + "1", 23, bytes.NewReader(b[:23])}}
		base, sorted, e := Resolve(v[0], v)
		if e != nil || base != "a" {
			t.Fatal(e)
		}
		if _, e = run(t, sorted, limits, ""); e != nil {
			t.Fatal(e)
		}
		if _, _, e = Resolve(v[0], v[:1]); e == nil || !strings.Contains(e.Error(), name+"1") {
			t.Fatal(e)
		}
	}
}

func TestDictionaryAdmission(t *testing.T) {
	n, e := dictionary(lz2, []byte{37})
	if e != nil || n != 1536<<20 {
		t.Fatal(n, e)
	}
}

func TestRARVolumes(t *testing.T) {
	for _, names := range [][]string{{"new.rar"}, {"old.rar"}, {"split.part1.rar", "split.part2.rar", "split.part3.rar"}, {"oldsplit.rar", "oldsplit.r00", "oldsplit.r01"}} {
		t.Run(names[0], func(t *testing.T) {
			var v Volumes
			for _, name := range names {
				b, e := os.ReadFile("testdata/" + name)
				if e != nil {
					t.Fatal(e)
				}
				v = append(v, Volume{name, name, int64(len(b)), bytes.NewReader(b)})
			}
			_, v, e := Resolve(v[len(v)-1], v)
			if e != nil {
				t.Fatal(e)
			}
			var out bytes.Buffer
			_, e = Walk(t.Context(), v, limits, "", func(Info) error { return nil }, func(a Entry, r io.Reader) error { _, e := io.Copy(&out, r); return e })
			want := "archive fixture\n"
			if len(v) > 1 {
				want = strings.Repeat("sample", 2500)
			}
			if e != nil || out.String() != want {
				t.Fatalf("RAR output %d, error %v", out.Len(), e)
			}
			if len(v) > 1 {
				if _, e = run(t, v[:2], limits, ""); e == nil || !strings.Contains(e.Error(), names[2]) {
					t.Fatalf("missing final volume: %v", e)
				}
			}
		})
	}
}

func TestSevenHeaderAdmission(t *testing.T) {
	b, e := os.ReadFile("testdata/plain.7z")
	if e != nil {
		t.Fatal(e)
	}
	start := 32 + binary.LittleEndian.Uint64(b[12:])
	header := b[start:]
	i := bytes.Index(header, []byte{0x21, 0x21, 1, 0})
	if i < 0 {
		t.Fatal("missing LZMA2 coder")
	}
	header[i+3] = 37
	binary.LittleEndian.PutUint32(b[28:], crc32.ChecksumIEEE(header))
	binary.LittleEndian.PutUint32(b[8:], crc32.ChecksumIEEE(b[12:32]))
	if _, e = Walk(t.Context(), volumes("large.7z", b), limits, "", nil, nil); e != Memory {
		t.Fatal(e)
	}
}

func TestSymlinkAndSizes(t *testing.T) {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	h := &zip.FileHeader{Name: "link"}
	h.SetMode(os.ModeSymlink | 0777)
	w, _ := z.CreateHeader(h)
	w.Write([]byte("outside"))
	z.Close()
	skipped := false
	_, e := Walk(t.Context(), volumes("links.zip", b.Bytes()), limits, "", func(Info) error { return nil }, func(a Entry, r io.Reader) error { skipped = a.Skip && r == nil; return nil })
	if e != nil || !skipped {
		t.Fatal(e)
	}
	data := makeZip(t, "tiny", 1, 12)
	i := bytes.Index(data, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(data[i+24:], 1)
	if _, e = run(t, volumes("size.zip", data), limits, ""); e != Invalid {
		t.Fatal(e)
	}
}

func TestZIP64AndWriter(t *testing.T) {
	b, e := os.ReadFile("testdata/zip64.zip")
	if e != nil {
		t.Fatal(e)
	}
	info, e := run(t, volumes("zip64.zip", b), limits, "")
	if e != nil || info.Total != 16 {
		t.Fatal(info, e)
	}
	for name, method := range map[string]uint16{"audio.MP3": zip.Store, "notes.txt": zip.Deflate} {
		b = makeZip(t, name, 1, 16)
		z, e := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if e != nil || z.File[0].Method != method {
			t.Fatal(name, e)
		}
	}
}

func TestSevenCountLimit(t *testing.T) {
	// Keep even the unpatched reader safe by exercising a low configured limit.
	b := make([]byte, 32)
	copy(b, "7z\xbc\xaf\x27\x1c\x00\x04")
	b = append(b, 1, 5, 120)
	binary.LittleEndian.PutUint64(b[20:], 3)
	binary.LittleEndian.PutUint32(b[28:], crc32.ChecksumIEEE(b[32:]))
	binary.LittleEndian.PutUint32(b[8:], crc32.ChecksumIEEE(b[12:32]))
	if _, e := Walk(t.Context(), volumes("count.7z", b), limits, "", nil, nil); e != Entries {
		t.Fatal(e)
	}
}

func TestRARHeaderAdmission(t *testing.T) {
	b, e := os.ReadFile("testdata/new.rar")
	if e != nil {
		t.Fatal(e)
	}
	// RAR5 compression info, dictionary exponent 10 (128 MiB).
	b[44] = 81
	binary.LittleEndian.PutUint32(b[23:], crc32.ChecksumIEEE(b[27:68]))
	if _, e = Walk(t.Context(), volumes("large.rar", b), limits, "", nil, nil); e != Memory {
		t.Fatal(e)
	}
}

func TestArchiveNames(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"caf\x82.txt", "café.txt"}, {"a\u0085\u2028\u2029", "a___"}, {strings.Repeat("ü", 150) + ".txt", strings.Repeat("ü", 125) + ".txt"},
	} {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		if _, e := z.CreateHeader(&zip.FileHeader{Name: tc.name, NonUTF8: !utf8.ValidString(tc.name)}); e != nil {
			t.Fatal(e)
		}
		z.Close()
		_, e := Walk(t.Context(), volumes("names.zip", b.Bytes()), limits, "", func(Info) error { return nil }, func(a Entry, r io.Reader) error {
			if a.Name != tc.want {
				t.Errorf("got %q", a.Name)
			}
			_, e := io.Copy(io.Discard, r)
			return e
		})
		if e != nil {
			t.Fatal(e)
		}
	}
}

func TestMixedZipCRC(t *testing.T) {
	b, e := os.ReadFile("testdata/legacy.zip")
	if e != nil {
		t.Fatal(e)
	}
	src, e := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	if e = z.Copy(src.File[0]); e != nil {
		t.Fatal(e)
	}
	w, _ := z.CreateHeader(&zip.FileHeader{Name: "plain", Method: zip.Store})
	w.Write([]byte("damaged"))
	z.Close()
	out.Bytes()[bytes.Index(out.Bytes(), []byte("damaged"))] ^= 1
	if _, e = run(t, volumes("mixed.zip", out.Bytes()), limits, "fixture"); e != Invalid {
		t.Fatal(e)
	}
}

func TestVolumeWidths(t *testing.T) {
	for _, names := range [][]string{{"a.part1.rar", "a.part01.rar"}, {"a.7z.001", "a.7z.0001"}, {"a.zip.001", "a.zip.0001"}, {"a.r00", "a.r000", "a.rar"}} {
		var v Volumes
		for _, n := range names {
			v = append(v, Volume{Name: n, ID: n})
		}
		for _, f := range v[:2] {
			_, set, e := Resolve(f, v)
			if e != nil || len(set) != len(v)-1 || set[len(set)-1].ID != f.ID {
				t.Errorf("%s %v %v", f.Name, set, e)
			}
		}
	}
	var v Volumes
	for i := 1; i <= 10; i++ {
		n := fmt.Sprintf("a.part%d.rar", i)
		v = append(v, Volume{Name: n, ID: n})
	}
	if _, set, e := Resolve(v[9], v); e != nil || len(set) != 10 {
		t.Fatal(set, e)
	}
}
