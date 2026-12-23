package caption

import (
	"encoding/base64"
	"errors"
	"math"
	"strings"
	"testing"
	"unicode/utf16"

	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
)

// u16 counts UTF-16 code units independently of the package's own helper.
func u16(s string) int { return len(utf16.Encode([]rune(s))) }

func testKey(t *testing.T) *tgcrypto.MasterKey {
	t.Helper()
	mk, err := tgcrypto.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	return &mk
}

func sampleMeta() Meta {
	return Meta{
		Path:        "/Movies/Interstellar.2014.2160p.mkv",
		User:        "alice",
		ID:          "7f3a0c1e9b2d4a6f8e0c1b3d5f7a9c2e",
		Part:        2,
		Parts:       30,
		Offset:      2097152000,
		Size:        62597101568,
		MTime:       1764670000,
		PartHash:    strings.Repeat("ab", 32),
		ContentHash: strings.Repeat("cd", 32),
		Encrypted:   false,
	}
}

// worstMeta is the longest machine line a valid Meta can produce.
func worstMeta(path string) Meta {
	return Meta{
		Path:        path,
		User:        strings.Repeat("u", 32),
		ID:          strings.Repeat("f", 32),
		Part:        9999,
		Parts:       9999,
		Offset:      math.MaxInt64,
		Size:        math.MaxInt64,
		MTime:       math.MinInt64, // 20 characters with the sign
		PartHash:    strings.Repeat("e", 64),
		ContentHash: strings.Repeat("d", 64),
		Encrypted:   true,
		Starred:     true, Archived: true, Hidden: true,
	}
}

// asciiPath builds a valid absolute path of exactly n bytes (n >= 2) from
// components of at most 200 bytes.
func asciiPath(n int) string {
	var b strings.Builder
	for b.Len() < n {
		rem := n - b.Len() - 1 // bytes left after the next '/'
		if rem < 1 {
			panic("asciiPath: cannot end on a separator")
		}
		c := min(rem, 200)
		if rem-c == 1 { // never leave room for only a lone '/'
			c--
		}
		b.WriteByte('/')
		b.WriteString(strings.Repeat("x", c))
	}
	return b.String()
}

func TestPlainRoundTrip(t *testing.T) {
	m := sampleMeta()
	c, err := Encode(m, Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "/Movies/Interstellar.2014.2160p.mkv\n#tgd1 u=alice id=7f3a0c1e9b2d4a6f8e0c1b3d5f7a9c2e part=2/30 off=2097152000 size=62597101568 mt=1764670000 ph=" +
		strings.Repeat("ab", 32) + " ch=" + strings.Repeat("cd", 32) + " enc=0"
	if c != want {
		t.Fatalf("caption mismatch\n got %q\nwant %q", c, want)
	}
	got, err := Parse(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != m {
		t.Fatalf("round trip: got %+v want %+v", got, m)
	}

	// ch is optional: absent on the wire, empty after parsing.
	m.ContentHash = ""
	c, err = Encode(m, Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c, " ch=") {
		t.Fatalf("empty content hash must be omitted: %q", c)
	}
	if got, err = Parse(c, nil); err != nil || got != m {
		t.Fatalf("round trip without ch: %+v, %v", got, err)
	}
}

func TestPlainCaptionOmitsContentHashOfEncryptedFile(t *testing.T) {
	m := sampleMeta()
	m.Encrypted = true
	c, err := Encode(m, Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c, "ch=") || !strings.HasSuffix(c, " enc=1") {
		t.Fatalf("plain caption of encrypted file leaks ch or lacks enc=1: %q", c)
	}
	got, err := Parse(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContentHash != "" || !got.Encrypted {
		t.Fatalf("parsed %+v", got)
	}

	// In an encrypted caption the content hash is sealed, so it is kept.
	mk := testKey(t)
	c, err = Encode(m, Encrypted, mk)
	if err != nil {
		t.Fatal(err)
	}
	if got, err = Parse(c, mk); err != nil || got != m {
		t.Fatalf("encrypted caption must keep ch: %+v, %v", got, err)
	}
}

func TestParseToleratesTelegramWhitespace(t *testing.T) {
	m := sampleMeta()
	m.Path = "/Docs/trailing space " // inner whitespace of the path line is data
	c, err := Encode(m, Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.MTime = -86400 // before the epoch
	c, err = Encode(m, Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, variant := range map[string]string{
		"trailing newline and spaces": c + "\n  \t",
		"crlf":                        strings.Replace(c, "\n", "\r\n", 1) + "\r\n",
	} {
		got, err := Parse(variant, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != m {
			t.Fatalf("%s: got %+v want %+v", name, got, m)
		}
	}
}

func TestEncryptedRoundTrip(t *testing.T) {
	mk := testKey(t)
	m := sampleMeta()
	m.Encrypted = true
	c, err := Encode(m, Encrypted, mk)
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := strings.CutPrefix(c, "#tgd1e ")
	if !ok {
		t.Fatalf("missing prefix: %q", c)
	}
	if strings.ContainsAny(payload, "=+/ \n") {
		t.Fatalf("payload is not unpadded base64url: %q", payload)
	}
	if strings.Contains(c, m.Path) || strings.Contains(c, m.User) {
		t.Fatalf("encrypted caption leaks plaintext: %q", c)
	}
	got, err := Parse(c, mk)
	if err != nil {
		t.Fatal(err)
	}
	if got != m {
		t.Fatalf("round trip: got %+v want %+v", got, m)
	}

	// Random nonce: the same meta never produces the same caption twice.
	c2, err := Encode(m, Encrypted, mk)
	if err != nil {
		t.Fatal(err)
	}
	if c2 == c {
		t.Fatal("two encryptions produced identical captions")
	}

	// Wrong key and tampering are both rejected.
	if _, err := Parse(c, testKey(t)); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong key: got %v, want ErrDecrypt", err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(payload)
	raw[len(raw)/2] ^= 1
	tampered := "#tgd1e " + base64.RawURLEncoding.EncodeToString(raw)
	if _, err := Parse(tampered, mk); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("tampered: got %v, want ErrDecrypt", err)
	}
}

func TestEncryptedCaptionNeedsKey(t *testing.T) {
	mk := testKey(t)
	c, err := Encode(sampleMeta(), Encrypted, mk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(c, nil); !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("Parse without key: got %v, want ErrKeyRequired", err)
	}
	if _, err := Encode(sampleMeta(), Encrypted, nil); !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("Encode without key: got %v, want ErrKeyRequired", err)
	}
}

// TestWorstCaseFitsLimit: any path that passes ValidatePath, whatever its
// characters, fits next to the longest machine line in both caption modes,
// so switching the caption mode never strands a valid path.
func TestWorstCaseFitsLimit(t *testing.T) {
	mk := testKey(t)
	limit := MaxPathLen()
	if limit <= 1 {
		t.Fatalf("MaxPathLen = %d", limit)
	}
	bytesLen := func(s string) int { return len(s) }
	paths := map[string]string{
		"ascii":        asciiPath(limit),
		"2-byte runes": fillPath(t, "ç", 100, limit, bytesLen),
		"3-byte runes": fillPath(t, "€", 80, limit, bytesLen),
		"emoji":        fillPath(t, "😀", 60, limit, bytesLen),
	}
	for name, p := range paths {
		if err := ValidatePath(p); err != nil {
			t.Fatalf("%s: path of MaxPathLen rejected: %v", name, err)
		}
		for _, mode := range []Mode{Plain, Encrypted} {
			c, err := Encode(worstMeta(p), mode, mk)
			if err != nil {
				t.Fatalf("%s, mode %v: %v", name, mode, err)
			}
			if n := u16(c); n > CaptionLimit {
				t.Fatalf("%s, mode %v: worst-case caption is %d units, limit %d", name, mode, n, CaptionLimit)
			}
			got, err := Parse(c, mk)
			if err != nil {
				t.Fatalf("%s, mode %v: parse: %v", name, mode, err)
			}
			if got.Path != p || got.MTime != math.MinInt64 {
				t.Fatalf("%s, mode %v: round trip lost path or mt", name, mode)
			}
		}
	}

	long := asciiPath(limit + 1)
	err := ValidatePath(long)
	var tl *PathTooLongError
	if !errors.Is(err, ErrPathTooLong) || !errors.As(err, &tl) || tl.Limit != limit || tl.Len != limit+1 {
		t.Fatalf("MaxPathLen+1: got %v, want ErrPathTooLong with limit %d", err, limit)
	}
	for _, mode := range []Mode{Plain, Encrypted} {
		if _, err := Encode(worstMeta(long), mode, mk); !errors.Is(err, ErrPathTooLong) {
			t.Fatalf("mode %v: Encode accepted too-long path: %v", mode, err)
		}
	}
}

// TestLimitIsTight proves MaxPathLen is not a loose guess: with the
// documented worst-case machine line one more byte overflows 1024 units in
// the stricter (encrypted) mode.
func TestLimitIsTight(t *testing.T) {
	mk := testKey(t)
	line := worstCaseMachineLine()
	limit := MaxPathLen()
	sealed := func(plain string) int {
		c, err := seal(plain, mk)
		if err != nil {
			t.Fatal(err)
		}
		return u16(c)
	}
	if n := sealed(asciiPath(limit) + "\n" + line); n > CaptionLimit {
		t.Fatalf("at limit: %d units", n)
	}
	if n := sealed(asciiPath(limit+1) + "\n" + line); n <= CaptionLimit {
		t.Fatalf("limit not tight, one more byte still fits (%d)", n)
	}
	if n := u16(asciiPath(limit) + "\n" + line); n > CaptionLimit {
		t.Fatalf("plain worst case at limit: %d units", n)
	}
}

// fillPath builds a valid absolute path whose measure is exactly budget:
// components of at most perComp copies of unit, padded with ASCII 'a' at
// the end when the next unit (or separator plus unit) does not fit.
func fillPath(t *testing.T, unit string, perComp, budget int, measure func(string) int) string {
	t.Helper()
	p, inComp := "", perComp
	for {
		next := p
		if inComp == perComp {
			next += "/" + unit
		} else {
			next += unit
		}
		if measure(next) > budget {
			break
		}
		p = next
		if inComp == perComp {
			inComp = 1
		} else {
			inComp++
		}
	}
	for measure(p) < budget {
		p += "a"
	}
	if measure(p) != budget {
		t.Fatalf("fillPath: measure %d, budget %d", measure(p), budget)
	}
	return p
}

// TestLimitCountsUTF8Bytes: the limit is in UTF-8 bytes, so multi-byte
// characters (which cost more inside an encrypted caption than their UTF-16
// length suggests) cannot slip past it.
func TestLimitCountsUTF8Bytes(t *testing.T) {
	limit := MaxPathLen()
	bytesLen := func(s string) int { return len(s) }
	for _, unit := range []string{"ç", "€", "😀"} {
		p := fillPath(t, unit, 60, limit-len(unit)+1, bytesLen)
		if err := ValidatePath(p); err != nil {
			t.Fatalf("%s: within limit rejected: %v", unit, err)
		}
		for len(p) < limit {
			p += "a"
		}
		if err := ValidatePath(p); err != nil {
			t.Fatalf("%s: exactly at limit rejected: %v", unit, err)
		}
		over := p[:len(p)-1] + unit // one rune, len(unit)-1 bytes over
		if u16(over) > limit {
			t.Fatalf("%s: test construction: must fit in UTF-16 units so only byte counting rejects it", unit)
		}
		if err := ValidatePath(over); !errors.Is(err, ErrPathTooLong) {
			t.Fatalf("%s: one byte-heavy rune over: got %v, want ErrPathTooLong", unit, err)
		}
	}
}

func TestTurkishCharacters(t *testing.T) {
	mk := testKey(t)
	m := sampleMeta()
	m.Path = "/Belgeler/Çalışma Ğİ.txt"
	for _, mode := range []Mode{Plain, Encrypted} {
		c, err := Encode(m, mode, mk)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Parse(c, mk)
		if err != nil {
			t.Fatal(err)
		}
		if got.Path != "/Belgeler/Çalışma Ğİ.txt" {
			t.Fatalf("mode %v: path %q", mode, got.Path)
		}
	}
}

func TestC1PathRoundTrip(t *testing.T) {
	mk := testKey(t)
	m := sampleMeta()
	m.Path = "/Junqueiraâ\u0080\u0099s/Reklams\u008dz.pdf"
	for _, mode := range []Mode{Plain, Encrypted} {
		c, err := Encode(m, mode, mk)
		if err != nil {
			t.Fatalf("mode %v: %v", mode, err)
		}
		got, err := Parse(c, mk)
		if err != nil || got != m {
			t.Fatalf("mode %v: got %+v, want %+v (%v)", mode, got, m, err)
		}
	}
}

func TestNameRejectsControlAndSlash(t *testing.T) {
	bad := []string{"a/b", "a\x7fb", "a\u0085b", "", ".", "..",
		strings.Repeat("a", 256), "bad\xffutf8",
		// Telegram clients treat line and paragraph separators as line
		// breaks, so they could rewrite the caption's path line.
		"a\u2028b", "a\u2029b"}
	for r := rune(0); r <= 0x1f; r++ {
		bad = append(bad, "a"+string(r)+"b")
	}
	for _, name := range bad {
		if err := ValidateName(name); !errors.Is(err, ErrNameInvalid) {
			t.Errorf("ValidateName(%q) = %v, want ErrNameInvalid", name, err)
		}
	}
	good := []string{"a", "...", ".hidden", "Çalışma Ğİ.txt", "😀", "with space ", strings.Repeat("a", 255),
		strings.Repeat("ğ", 127), "Reklams\u008dz.pdf", "Junqueiraâ\u0080\u0099s.epub",
		"a\u0080b", "a\u0084b", "a\u0086b", "a\u009fb",
		// Format characters (Cf) build emoji: ZWJ sequences and the
		// emoji-presentation variation selector must stay valid.
		"👨‍👩‍👧.jpg", "❤️.png"}
	for _, name := range good {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) = %v, want nil", name, err)
		}
	}
}

func TestValidatePathShape(t *testing.T) {
	bad := map[string]error{
		"":                             ErrPathInvalid,
		"/":                            ErrPathInvalid,
		"a/b":                          ErrPathInvalid,
		"/a/":                          ErrPathInvalid,
		"/a//b":                        ErrPathInvalid,
		"/a/./b":                       ErrNameInvalid,
		"/a/../b":                      ErrNameInvalid,
		"/a/b\nc":                      ErrNameInvalid,
		"/a\x00":                       ErrNameInvalid,
		"//":                           ErrPathInvalid,
		"/" + strings.Repeat("a", 256): ErrNameInvalid,
	}
	for p, want := range bad {
		if err := ValidatePath(p); !errors.Is(err, want) {
			t.Errorf("ValidatePath(%q) = %v, want %v", p, err, want)
		}
	}
	for _, p := range []string{"/a", "/a/b.txt", "/ç/😀"} {
		if err := ValidatePath(p); err != nil {
			t.Errorf("ValidatePath(%q) = %v", p, err)
		}
	}
}

func TestParseIgnoresUnknownKeys(t *testing.T) {
	c, err := Encode(sampleMeta(), Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	extended := strings.Replace(c, " ph=", " zz=1 ph=", 1) + " future=x"
	got, err := Parse(extended, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != sampleMeta() {
		t.Fatalf("got %+v", got)
	}
}

func TestParseRejectsMalformed(t *testing.T) {
	good, err := Encode(sampleMeta(), Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	path, line, _ := strings.Cut(good, "\n")
	cases := map[string]string{
		"no machine line":   path,
		"wrong version":     path + "\n" + strings.Replace(line, "#tgd1 ", "#tgd2 ", 1),
		"extra line":        good + "\nmore",
		"relative path":     "Movies/x\n" + line,
		"bad part":          path + "\n" + strings.Replace(line, "part=2/30", "part=31/30", 1),
		"zero part":         path + "\n" + strings.Replace(line, "part=2/30", "part=0/30", 1),
		"part no slash":     path + "\n" + strings.Replace(line, "part=2/30", "part=2", 1),
		"negative size":     path + "\n" + strings.Replace(line, "size=62597101568", "size=-1", 1),
		"off beyond size":   path + "\n" + strings.Replace(line, "off=2097152000", "off=62597101569", 1),
		"bad enc":           path + "\n" + strings.Replace(line, "enc=0", "enc=2", 1),
		"bad mt":            path + "\n" + strings.Replace(line, "mt=1764670000", "mt=1.5", 1),
		"mt overflow":       path + "\n" + strings.Replace(line, "mt=1764670000", "mt=9223372036854775808", 1),
		"duplicate key":     good + " u=bob",
		"token without =":   good + " junk",
		"empty value":       path + "\n" + strings.Replace(line, "u=alice", "u=", 1),
		"bad encrypted b64": "#tgd1e !!!",
		"short encrypted":   "#tgd1e " + base64.RawURLEncoding.EncodeToString(make([]byte, 10)),
	}
	for _, req := range []string{"u=", "id=", "part=", "off=", "size=", "mt=", "ph=", "enc="} {
		var kept []string
		for _, f := range strings.Fields(line) {
			if !strings.HasPrefix(f, req) {
				kept = append(kept, f)
			}
		}
		cases["missing "+req] = path + "\n" + strings.Join(kept, " ")
	}
	mk := testKey(t)
	for name, c := range cases {
		if _, err := Parse(c, mk); err == nil {
			t.Errorf("%s: Parse(%q) succeeded", name, c)
		}
	}
}

func TestEncodeRejectsInvalidMeta(t *testing.T) {
	mk := testKey(t)
	mut := map[string]func(*Meta){
		"user with space":   func(m *Meta) { m.User = "al ice" },
		"user with =":       func(m *Meta) { m.User = "a=b" },
		"user with newline": func(m *Meta) { m.User = "a\nb" },
		"user with C1":      func(m *Meta) { m.User = "a\u008db" },
		"empty user":        func(m *Meta) { m.User = "" },
		"user too long":     func(m *Meta) { m.User = strings.Repeat("u", 33) },
		"id with =":         func(m *Meta) { m.ID = "x=y" },
		"id with tab":       func(m *Meta) { m.ID = "x\ty" },
		"id too long":       func(m *Meta) { m.ID = strings.Repeat("f", 33) },
		"empty ph":          func(m *Meta) { m.PartHash = "" },
		"ph with space":     func(m *Meta) { m.PartHash = "ab cd" },
		"ph too long":       func(m *Meta) { m.PartHash = strings.Repeat("a", 65) },
		"ch with =":         func(m *Meta) { m.ContentHash = "a=b" },
		"ch too long":       func(m *Meta) { m.ContentHash = strings.Repeat("a", 65) },
		"part zero":         func(m *Meta) { m.Part = 0 },
		"part > parts":      func(m *Meta) { m.Part = 31 },
		"parts too many":    func(m *Meta) { m.Part, m.Parts = 1, 10000 },
		"negative offset":   func(m *Meta) { m.Offset = -1 },
		"offset > size":     func(m *Meta) { m.Offset = m.Size + 1 },
		"bad path":          func(m *Meta) { m.Path = "relative" },
	}
	for name, f := range mut {
		m := sampleMeta()
		f(&m)
		for _, mode := range []Mode{Plain, Encrypted} {
			if _, err := Encode(m, mode, mk); err == nil {
				t.Errorf("%s (mode %v): Encode succeeded", name, mode)
			}
		}
	}
	if _, err := Encode(sampleMeta(), Mode(7), mk); err == nil {
		t.Error("unknown mode accepted")
	}
}

func TestCaptionFlags(t *testing.T) {
	mk := testKey(t)
	for _, flags := range []string{"", "s", "ah", "sah"} {
		m := sampleMeta()
		m.Starred = strings.Contains(flags, "s")
		m.Archived = strings.Contains(flags, "a")
		m.Hidden = strings.Contains(flags, "h")
		for _, mode := range []Mode{Plain, Encrypted} {
			c, err := Encode(m, mode, mk)
			if err != nil {
				t.Fatal(err)
			}
			if mode == Plain && flags != "" {
				if !strings.HasSuffix(c, " f="+flags) {
					t.Fatalf("noncanonical flags: %q", c)
				}
			} else if strings.Contains(c, " f=") {
				t.Fatalf("unexpected plaintext flags: %q", c)
			}
			if got, err := Parse(c, mk); err != nil || got != m {
				t.Fatalf("mode %v, flags %q: got %+v, %v", mode, flags, got, err)
			}
		}
	}
	legacy, err := Encode(sampleMeta(), Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m, err := Parse(legacy+" f=has", nil); err != nil || !m.Starred || !m.Archived || !m.Hidden {
		t.Fatalf("unordered flags: %+v, %v", m, err)
	}
	for _, flags := range []string{"", "ss", "aha", "hh", "sx", "S", "s f=a"} {
		if _, err := Parse(legacy+" f="+flags, nil); !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrMetaInvalid) {
			t.Errorf("invalid flags %q: %v", flags, err)
		}
	}
}

func TestStoredPathBeforeFlags(t *testing.T) {
	m := sampleMeta()
	m.Path = asciiPath(413)
	m.Starred, m.Archived, m.Hidden = true, true, true
	mk := testKey(t)
	for _, mode := range []Mode{Plain, Encrypted} {
		c, err := EncodeStored(m, mode, mk)
		if err != nil || u16(c) > CaptionLimit {
			t.Fatalf("legacy path in %v: %d units, %v", mode, u16(c), err)
		}
		if got, err := Parse(c, mk); err != nil || got != m {
			t.Fatalf("legacy path in %v: %+v, %v", mode, got, err)
		}
	}
	if _, err := EncodeStored(worstMeta(m.Path), Encrypted, mk); !errors.Is(err, ErrPathTooLong) {
		t.Fatalf("oversized encrypted caption: %v", err)
	}
}

// ed makes an edit visible to Telegram without taking path budget: it fits
// next to the longest stored path in plain captions and encrypted captions
// do without it.
func TestEditedCaption(t *testing.T) {
	if MaxPathLen() != 407 {
		t.Fatalf("path budget changed to %d", MaxPathLen())
	}
	mk := testKey(t)
	for _, path := range []string{asciiPath(MaxPathLen()), asciiPath(MaxStoredPathLen)} {
		m := worstMeta(path)
		before, err := EncodeStored(m, Plain, nil)
		if err != nil {
			t.Fatal(err)
		}
		m.Edited = math.MinInt64
		after, err := EncodeStored(m, Plain, nil)
		if err != nil || after == before || u16(after) > CaptionLimit {
			t.Fatalf("edited caption of %d units: %v\n%s", u16(after), err, after)
		}
		want, _ := Parse(before, nil)
		if got, err := Parse(after, nil); err != nil || got != want {
			t.Fatalf("parsed %+v, want %+v: %v", got, want, err)
		}
	}
	m := worstMeta(asciiPath(MaxPathLen()))
	m.Edited = math.MinInt64
	if c, err := Encode(m, Encrypted, mk); err != nil || u16(c) > CaptionLimit {
		t.Fatalf("encrypted caption: %v", err)
	}
}
