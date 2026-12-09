package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/GokhanOfficial/telegramdrive/internal/crypto"
)

// testKey returns a synthetic auth key whose byte i is i%256.
func testKey() [256]byte {
	var k [256]byte
	for i := range k {
		k[i] = byte(i % 256)
	}
	return k
}

// telethonSchema is the schema Telethon's SQLiteSession creates (version 7).
var telethonSchema = []string{
	`CREATE TABLE version (version integer primary key)`,
	`CREATE TABLE sessions (dc_id integer primary key, server_address text, port integer, auth_key blob, takeout_id integer)`,
	`CREATE TABLE entities (id integer primary key, hash integer not null, username text, phone integer, name text, date integer)`,
	`CREATE TABLE sent_files (md5_digest blob, file_size integer, type integer, id integer, hash integer, primary key(md5_digest, file_size, type))`,
	`CREATE TABLE update_state (id integer primary key, pts integer, qts integer, date integer, seq integer)`,
	`INSERT INTO version VALUES (7)`,
}

type telethonRow struct {
	dc   int
	addr string
	port int
	key  []byte
}

// writeTelethonFile creates a Telethon-style SQLite session file with rows and
// returns its path.
func writeTelethonFile(t *testing.T, rows ...telethonRow) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user.session")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range telethonSchema {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO sessions VALUES (?, ?, ?, ?, NULL)`, r.dc, r.addr, r.port, r.key); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTelethonFile(t *testing.T) {
	key := testKey()
	path := writeTelethonFile(t, telethonRow{4, "149.154.167.91", 443, key[:]})
	past := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	d, err := ParseTelethonFile(path)
	if err != nil {
		t.Fatalf("ParseTelethonFile: %v", err)
	}
	want := Data{DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key}
	if d != want {
		t.Fatalf("parsed %v, want %v (keys equal: %v)", d, want, d.AuthKey == want.AuthKey)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("session file bytes changed by parsing")
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(past) {
		t.Fatalf("session file mtime changed: %v, want %v", st.ModTime(), past)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("parsing left side files next to the session: %v", entries)
	}
}

// A Telethon script that holds the session open (even inside a write
// transaction) must not block an import, and the import must not take locks.
func TestTelethonFileWhileLockedByOwner(t *testing.T) {
	key := testKey()
	path := writeTelethonFile(t, telethonRow{4, "149.154.167.91", 443, key[:]})

	owner, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx := context.Background()
	conn, err := owner.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, `ROLLBACK`) //nolint:errcheck

	d, err := ParseTelethonFile(path)
	if err != nil {
		t.Fatalf("ParseTelethonFile while owner holds an exclusive lock: %v", err)
	}
	if d.DC != 4 || d.AuthKey != key {
		t.Fatalf("parsed %v", d)
	}
	// The owner can still write: the import held no lock.
	if _, err := conn.ExecContext(ctx, `UPDATE sessions SET port = 80`); err != nil {
		t.Fatalf("owner write after import: %v", err)
	}
}

func TestTelethonFileSpecialPath(t *testing.T) {
	key := testKey()
	src := writeTelethonFile(t, telethonRow{2, "2001:67c:4e8:f002::a", 443, key[:]})
	dir := filepath.Join(t.TempDir(), "my sessions?#%20")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "a b.session")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := ParseTelethonFile(path)
	if err != nil {
		t.Fatalf("ParseTelethonFile(%q): %v", path, err)
	}
	if d.DC != 2 || d.Addr != "2001:67c:4e8:f002::a" || d.Port != 443 || d.AuthKey != key {
		t.Fatalf("parsed %v", d)
	}
}

func TestTelethonFileRejects(t *testing.T) {
	key := testKey()
	cases := map[string][]telethonRow{
		"no rows":    nil,
		"two rows":   {{4, "149.154.167.91", 443, key[:]}, {2, "149.154.167.51", 443, key[:]}},
		"short key":  {{4, "149.154.167.91", 443, key[:255]}},
		"null key":   {{4, "149.154.167.91", 443, nil}},
		"zero key":   {{4, "149.154.167.91", 443, make([]byte, 256)}},
		"bad dc":     {{0, "149.154.167.91", 443, key[:]}},
		"bad ip":     {{4, "venus.web.telegram.org", 443, key[:]}},
		"bad port":   {{4, "149.154.167.91", 0, key[:]}},
		"large port": {{4, "149.154.167.91", 70000, key[:]}},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			if d, err := ParseTelethonFile(writeTelethonFile(t, rows...)); err == nil {
				t.Fatalf("accepted: %v", d)
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.session")
		if _, err := ParseTelethonFile(path); err == nil {
			t.Fatal("accepted a missing file")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("parsing a missing file created it (stat err %v)", err)
		}
	})
	t.Run("not sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "junk.session")
		if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseTelethonFile(path); err == nil {
			t.Fatal("accepted a non-SQLite file")
		}
	})
}

// telethonString encodes like Telethon's StringSession.save.
func telethonString(dc byte, ip netip.Addr, port uint16, key [256]byte) string {
	b := []byte{dc}
	b = append(b, ip.AsSlice()...)
	b = binary.BigEndian.AppendUint16(b, port)
	b = append(b, key[:]...)
	return "1" + base64.URLEncoding.EncodeToString(b)
}

func TestTelethonStringIPv4AndIPv6(t *testing.T) {
	key := testKey()
	cases := []struct {
		name string
		dc   byte
		ip   string
		port uint16
	}{
		{"ipv4", 4, "149.154.167.91", 443},
		{"ipv6", 2, "2001:67c:4e8:f002::a", 443},
		{"other port", 1, "149.154.175.53", 80},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := telethonString(c.dc, netip.MustParseAddr(c.ip), c.port, key)
			d, err := ParseTelethonString(s)
			if err != nil {
				t.Fatalf("ParseTelethonString: %v", err)
			}
			want := Data{DC: int(c.dc), Addr: c.ip, Port: int(c.port), AuthKey: key}
			if d != want {
				t.Fatalf("parsed %v, want %v", d, want)
			}
			// Unpadded and whitespace-wrapped copies (as pasted) parse the same.
			for _, v := range []string{strings.TrimRight(s, "="), " " + s + "\n"} {
				if d2, err := ParseTelethonString(v); err != nil || d2 != want {
					t.Fatalf("variant %q: %v, %v", v, d2, err)
				}
			}
		})
	}
}

func TestTelethonStringRejects(t *testing.T) {
	key := testKey()
	good := telethonString(4, netip.MustParseAddr("149.154.167.91"), 443, key)
	raw, _ := base64.URLEncoding.DecodeString(good[1:])
	cases := map[string]string{
		"empty":         "",
		"wrong version": "2" + good[1:],
		"bad base64":    "1!!!" + good[4:],
		"short":         "1" + base64.URLEncoding.EncodeToString(raw[:262]),
		"dc zero":       "1" + base64.URLEncoding.EncodeToString(append([]byte{0}, raw[1:]...)),
		"zero port":     telethonString(4, netip.MustParseAddr("149.154.167.91"), 0, key),
		"zero key":      telethonString(4, netip.MustParseAddr("149.154.167.91"), 443, [256]byte{}),
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			if d, err := ParseTelethonString(s); err == nil {
				t.Fatalf("accepted: %v", d)
			}
		})
	}
}

func TestSessionStringParsersRejectTruncatedBase64(t *testing.T) {
	key := testKey()
	telethon := telethonString(4, netip.MustParseAddr("149.154.167.91"), 443, key)
	pyrogram := pyrogramString("current", 4, 12345, false, key, 7_123_456_789, false)
	for _, tc := range []struct {
		name  string
		in    string
		parse func(string) (Data, error)
	}{
		{"Telethon", telethon[:len(telethon)-4], ParseTelethonString},
		{"Pyrogram", pyrogram[:len(pyrogram)-4], ParsePyrogramString},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if d, err := tc.parse(tc.in); err == nil {
				t.Fatalf("accepted truncated session string as %v", d)
			}
		})
	}
}

// pyrogramString encodes like Pyrogram's Storage.export_session_string for the
// given struct layout ("current" >BI?256sQ?, "old32" >B?256sI?, "old64" >B?256sQ?).
func pyrogramString(layout string, dc byte, apiID uint32, test bool, key [256]byte, userID uint64, bot bool) string {
	boolByte := func(v bool) byte {
		if v {
			return 1
		}
		return 0
	}
	b := []byte{dc}
	if layout == "current" {
		b = binary.BigEndian.AppendUint32(b, apiID)
	}
	b = append(b, boolByte(test))
	b = append(b, key[:]...)
	if layout == "old32" {
		b = binary.BigEndian.AppendUint32(b, uint32(userID))
	} else {
		b = binary.BigEndian.AppendUint64(b, userID)
	}
	b = append(b, boolByte(bot))
	return strings.TrimRight(base64.URLEncoding.EncodeToString(b), "=")
}

func TestPyrogramStringBothLayouts(t *testing.T) {
	key := testKey()
	cases := []struct {
		layout string
		dc     byte
		user   uint64
		bot    bool
		size   int
		addr   string
	}{
		{"current", 4, 7_123_456_789, false, 271, "149.154.167.91"},
		{"current", 5, 42, true, 271, "91.108.56.130"},
		{"old64", 2, 6_000_000_001, false, 267, "149.154.167.51"},
		{"old32", 1, 123_456_789, true, 263, "149.154.175.53"},
		{"old32", 3, 987, false, 263, "149.154.175.100"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s-dc%d", c.layout, c.dc), func(t *testing.T) {
			s := pyrogramString(c.layout, c.dc, 12345, false, key, c.user, c.bot)
			if raw, _ := base64.RawURLEncoding.DecodeString(s); len(raw) != c.size {
				t.Fatalf("fixture is %d bytes, want %d", len(raw), c.size)
			}
			d, err := ParsePyrogramString(s)
			if err != nil {
				t.Fatalf("ParsePyrogramString: %v", err)
			}
			want := Data{DC: int(c.dc), Addr: c.addr, Port: 443, AuthKey: key, UserID: int64(c.user), Bot: c.bot}
			if d != want {
				t.Fatalf("parsed %v, want %v", d, want)
			}
			// Padded input is accepted too.
			padded := s + strings.Repeat("=", (4-len(s)%4)%4)
			if d2, err := ParsePyrogramString(padded); err != nil || d2 != want {
				t.Fatalf("padded: %v, %v", d2, err)
			}
		})
	}
}

func TestPyrogramStringRejects(t *testing.T) {
	key := testKey()
	cases := map[string]string{
		"empty":         "",
		"bad dc":        pyrogramString("current", 6, 1, false, key, 1, false),
		"dc zero":       pyrogramString("current", 0, 1, false, key, 1, false),
		"test mode":     pyrogramString("current", 2, 1, true, key, 1, false),
		"zero key":      pyrogramString("current", 2, 1, false, [256]byte{}, 1, false),
		"bad bool":      strings.TrimRight(base64.URLEncoding.EncodeToString(append(mustRaw(t, pyrogramString("current", 2, 1, false, key, 1, false))[:270], 2)), "="),
		"user overflow": pyrogramString("current", 2, 1, false, key, 1<<63, false),
		"wrong size":    base64.RawURLEncoding.EncodeToString(make([]byte, 270)),
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			if d, err := ParsePyrogramString(s); err == nil {
				t.Fatalf("accepted: %v", d)
			}
		})
	}
	t.Run("test mode error", func(t *testing.T) {
		_, err := ParsePyrogramString(cases["test mode"])
		if !errors.Is(err, ErrTestMode) {
			t.Fatalf("err = %v, want ErrTestMode", err)
		}
	})
}

func mustRaw(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseAutodetect(t *testing.T) {
	key := testKey()
	file := writeTelethonFile(t, telethonRow{4, "149.154.167.91", 443, key[:]})
	tv4 := telethonString(4, netip.MustParseAddr("149.154.167.92"), 443, key)
	tv6 := telethonString(2, netip.MustParseAddr("2001:67c:4e8:f002::a"), 443, key)
	cases := []struct {
		name  string
		input string
		want  Data
	}{
		{"telethon file", file, Data{DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key}},
		{"telethon string ipv4", tv4, Data{DC: 4, Addr: "149.154.167.92", Port: 443, AuthKey: key}},
		{"telethon string ipv6", tv6, Data{DC: 2, Addr: "2001:67c:4e8:f002::a", Port: 443, AuthKey: key}},
		{"pyrogram current", pyrogramString("current", 4, 1, false, key, 99, false),
			Data{DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key, UserID: 99}},
		{"pyrogram old64", pyrogramString("old64", 2, 0, false, key, 98, true),
			Data{DC: 2, Addr: "149.154.167.51", Port: 443, AuthKey: key, UserID: 98, Bot: true}},
		// 263 bytes like a Telethon IPv4 string: must not be taken for one.
		{"pyrogram old32", pyrogramString("old32", 3, 0, false, key, 97, false),
			Data{DC: 3, Addr: "149.154.175.100", Port: 443, AuthKey: key, UserID: 97}},
		{"pasted with newline", tv4 + "\n", Data{DC: 4, Addr: "149.154.167.92", Port: 443, AuthKey: key}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := Parse(c.input)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if d != c.want {
				t.Fatalf("parsed %v, want %v", d, c.want)
			}
		})
	}
	// A recognized format with invalid content reports the real problem, not
	// ErrUnknownFormat.
	_, err := Parse(pyrogramString("current", 2, 1, true, key, 1, false))
	if !errors.Is(err, ErrTestMode) {
		t.Fatalf("Parse(test-mode pyrogram) err = %v, want ErrTestMode", err)
	}
}

// TestParseStringNeverReadsFiles: ParseString, the parser for input from
// the web or admin API, accepts session strings only; a path, even of a
// valid Telethon session file, is not opened.
func TestParseStringNeverReadsFiles(t *testing.T) {
	key := testKey()
	file := writeTelethonFile(t, telethonRow{4, "149.154.167.91", 443, key[:]})
	if _, err := Parse(file); err != nil {
		t.Fatalf("Parse(file) = %v; the file is valid", err)
	}
	for _, in := range []string{file, filepath.Dir(file), "/etc/passwd", "./" + filepath.Base(file)} {
		if _, err := ParseString(in); !errors.Is(err, ErrUnknownFormat) {
			t.Fatalf("ParseString(path) err = %v, want ErrUnknownFormat", err)
		}
	}
	tv4 := telethonString(4, netip.MustParseAddr("149.154.167.92"), 443, key)
	for in, want := range map[string]Data{
		tv4 + "\n": {DC: 4, Addr: "149.154.167.92", Port: 443, AuthKey: key},
		pyrogramString("current", 4, 1, false, key, 99, false): {DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key, UserID: 99},
		pyrogramString("old32", 3, 0, false, key, 97, false):   {DC: 3, Addr: "149.154.175.100", Port: 443, AuthKey: key, UserID: 97},
	} {
		d, err := ParseString(in)
		if err != nil || d != want {
			t.Fatalf("ParseString = %v, %v; want %v", d, err, want)
		}
	}
	if _, err := ParseString(pyrogramString("current", 2, 1, true, key, 1, false)); !errors.Is(err, ErrTestMode) {
		t.Fatalf("ParseString(test-mode pyrogram) err = %v, want ErrTestMode", err)
	}
	if _, err := ParseString("hello"); !errors.Is(err, ErrUnknownFormat) {
		t.Fatalf("ParseString(garbage) err = %v, want ErrUnknownFormat", err)
	}
}

func TestUnknownFormat(t *testing.T) {
	for name, in := range map[string]string{
		"empty":         "",
		"garbage":       "hello world",
		"missing path":  filepath.Join(t.TempDir(), "nope.session"),
		"wrong length":  base64.RawURLEncoding.EncodeToString(make([]byte, 100)),
		"telethon v2":   "2" + base64.URLEncoding.EncodeToString(make([]byte, 263)),
		"huge":          strings.Repeat("A", 1<<20),
		"one then junk": "1" + strings.Repeat("!", 351),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(in); !errors.Is(err, ErrUnknownFormat) {
				t.Fatalf("err = %v, want ErrUnknownFormat", err)
			}
		})
	}
}

func TestDataNeverPrintsAuthKey(t *testing.T) {
	var key [256]byte
	for i := range key {
		key[i] = 0xAB
	}
	d := Data{DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key, UserID: 5}
	leaks := []string{"171", "abab", "ABAB", string([]byte{0xAB, 0xAB})}
	var outs []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%d", "%x", "%X", "%q", "%T %v"} {
		outs = append(outs, fmt.Sprintf(verb, d), fmt.Sprintf(verb, &d), fmt.Sprintf(verb, []Data{d}))
	}
	outs = append(outs, fmt.Sprint(d), fmt.Sprintln(d), d.String(), d.GoString())
	for _, v := range []any{d, &d, []Data{d}, struct{ S Data }{d}, map[string]Data{"k": d}} {
		j, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%T): %v", v, err)
		}
		if !strings.Contains(string(j), "redacted") {
			t.Fatalf("json.Marshal(%T) = %s, want the redacted form", v, j)
		}
		outs = append(outs, string(j))
	}
	txt, err := d.MarshalText()
	if err != nil || !strings.Contains(string(txt), "redacted") {
		t.Fatalf("MarshalText = %q, %v; want the redacted form", txt, err)
	}
	outs = append(outs, string(txt))
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("import", "session", d)
	slog.New(slog.NewTextHandler(&logged, nil)).Info("import", "session", d)
	outs = append(outs, logged.String())
	for _, out := range outs {
		for _, l := range leaks {
			if strings.Contains(out, l) {
				t.Fatalf("output leaks auth key bytes (%q): %s", l, out)
			}
		}
	}
	if s := fmt.Sprint(d); !strings.Contains(s, "149.154.167.91") || !strings.Contains(s, "redacted") {
		t.Fatalf("String() = %q, want address and a redaction marker", s)
	}
}

func TestValidate(t *testing.T) {
	key := testKey()
	for _, d := range []Data{
		{DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key},
		{DC: 2, Addr: "2001:67c:4e8:f002::a", Port: 80, AuthKey: key, UserID: 1, Bot: true},
	} {
		if err := d.Validate(); err != nil {
			t.Fatalf("Validate(%v): %v", d, err)
		}
	}
	for name, d := range map[string]Data{
		"zero":      {},
		"zero key":  {DC: 4, Addr: "149.154.167.91", Port: 443},
		"bad dc":    {DC: 9, Addr: "149.154.167.91", Port: 443, AuthKey: key},
		"bad addr":  {DC: 4, Addr: "example.org", Port: 443, AuthKey: key},
		"bad port":  {DC: 4, Addr: "149.154.167.91", Port: 0, AuthKey: key},
		"dc zero":   {DC: 0, Addr: "149.154.167.91", Port: 443, AuthKey: key},
		"no addr":   {DC: 4, Port: 443, AuthKey: key},
		"big port":  {DC: 4, Addr: "149.154.167.91", Port: 65536, AuthKey: key},
		"test mode": {DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key, TestMode: true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := d.Validate(); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestSealOpen(t *testing.T) {
	mk, err := crypto.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testKey()
	js := []byte(`{"Version":1,"Data":{"DC":4,"Addr":"149.154.167.91:443","AuthKey":"` +
		base64.StdEncoding.EncodeToString(key[:]) + `"}}`)
	sealed, err := Seal(mk, js)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(sealed, js[:16]) || bytes.Contains(sealed, []byte("AuthKey")) {
		t.Fatal("sealed blob contains plaintext")
	}
	got, err := Open(mk, sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, js) {
		t.Fatal("round trip changed the session")
	}

	again, err := Seal(mk, js)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(again, sealed) {
		t.Fatal("two seals are identical: nonce is not random")
	}

	other, err := crypto.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(other, sealed); err == nil {
		t.Fatal("Open with the wrong key succeeded")
	}
	for _, i := range []int{0, 23, 24, len(sealed) - 1} {
		tampered := bytes.Clone(sealed)
		tampered[i] ^= 0x01
		if _, err := Open(mk, tampered); err == nil {
			t.Fatalf("Open accepted a blob tampered at byte %d", i)
		}
	}
	for _, n := range []int{0, 1, 24, 39} {
		if _, err := Open(mk, sealed[:n]); err == nil {
			t.Fatalf("Open accepted a %d-byte blob", n)
		}
	}
	// The AAD binds the blob to session storage: a blob sealed with the same
	// key and nonce layout but another AAD must not open.
	if _, err := Open(mk, sealWithAAD(t, mk, js, []byte("tgd-other-v1"))); err == nil {
		t.Fatal("Open accepted a blob sealed under another AAD")
	}
}

func TestSealOpenFixedVector(t *testing.T) {
	// Guards the stored layout (nonce || ciphertext, AAD "tgd-session-v1"):
	// a blob built by hand with XChaCha20-Poly1305 must open.
	var mk crypto.MasterKey
	for i := range mk {
		mk[i] = byte(i)
	}
	plain := []byte(`{"Version":1}`)
	blob := sealWithAAD(t, mk, plain, []byte("tgd-session-v1"))
	got, err := Open(mk, blob)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Open(hand-built blob) = %q, %v", got, err)
	}
}

// sealWithAAD builds nonce || XChaCha20-Poly1305(plain, aad) independently of Seal.
func sealWithAAD(t *testing.T, mk crypto.MasterKey, plain, aad []byte) []byte {
	t.Helper()
	aead, err := chacha20poly1305.NewX(mk[:])
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return aead.Seal(nonce, nonce, plain, aad)
}
