// Package session imports existing Telegram user sessions (a Telethon SQLite
// session file, a Telethon StringSession or a Pyrogram session string) into
// Data, and seals serialized sessions for storage in the database.
//
// It deliberately does not depend on gotd: the conversion to gotd's session
// format lives in internal/tg/gotd (ToGotd).
package session

import (
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// AuthKeySize is the size of an MTProto auth key in bytes.
const AuthKeySize = 256

var (
	// ErrUnknownFormat means the input is not a recognized session format.
	ErrUnknownFormat = errors.New("session: unknown session format")
	// ErrTestMode means the session belongs to Telegram's test servers, which
	// TelegramDrive does not support.
	ErrTestMode = errors.New("session: test-mode sessions are not supported")
)

// Data is an imported session: the home DC, its address and the auth key.
// UserID and Bot are known only for Pyrogram sessions (zero otherwise).
//
// Data never prints its AuthKey: String, GoString, Format and LogValue all
// redact it, and so do MarshalJSON and MarshalText (encoding/json,
// encoding/xml and other text encoders), which produce the String form.
// Data must never be serialized to persist or transmit it: store sessions
// only as gotd session data sealed with Seal, and give API responses their
// own DTOs without credentials.
type Data struct {
	DC       int
	Addr     string // IP address of the DC, without port
	Port     int
	AuthKey  [AuthKeySize]byte
	UserID   int64
	Bot      bool
	TestMode bool
}

// String describes d without its auth key.
func (d Data) String() string {
	return fmt.Sprintf("session.Data{DC:%d Addr:%s Port:%d UserID:%d Bot:%t TestMode:%t AuthKey:(redacted)}",
		d.DC, d.Addr, d.Port, d.UserID, d.Bot, d.TestMode)
}

// GoString is String: %#v must not print the auth key either.
func (d Data) GoString() string { return d.String() }

// Format prints String for every verb, so no verb (%d, %x, ...) can reach the
// auth key bytes.
func (d Data) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, d.String()) }

// LogValue keeps the auth key out of slog output (including JSON handlers).
func (d Data) LogValue() slog.Value { return slog.StringValue(d.String()) }

// MarshalJSON returns String as a JSON string: an accidental json.Marshal
// (an API response, a job payload) cannot leak the auth key. The result
// cannot be parsed back; Data is not meant to be serialized.
func (d Data) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// MarshalText returns String, for text encoders (encoding/xml, map keys).
func (d Data) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// Validate reports whether d is a usable production session.
func (d Data) Validate() error {
	if d.TestMode {
		return ErrTestMode
	}
	if d.DC < 1 || d.DC > len(productionDCs) {
		return fmt.Errorf("session: invalid DC %d", d.DC)
	}
	if a, err := netip.ParseAddr(d.Addr); err != nil || a.Zone() != "" {
		return fmt.Errorf("session: invalid DC address %q", d.Addr)
	}
	if d.Port < 1 || d.Port > math.MaxUint16 {
		return fmt.Errorf("session: invalid port %d", d.Port)
	}
	if d.AuthKey == [AuthKeySize]byte{} {
		return errors.New("session: empty auth key")
	}
	return nil
}

// productionDCs are the production DC addresses (index = DC id - 1), used for
// Pyrogram sessions, which carry no address.
var productionDCs = [...]string{
	"149.154.175.53",
	"149.154.167.51",
	"149.154.175.100",
	"149.154.167.91",
	"91.108.56.130",
}

const productionPort = 443

// maxStringLen bounds session strings before decoding; real ones are ~370
// characters.
const maxStringLen = 1024

// ParseTelethonFile reads a Telethon SQLite session file. The file is opened
// read-only and immutable, so a session in use by a running Telethon client is
// never locked or modified.
func ParseTelethonFile(path string) (Data, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Data{}, fmt.Errorf("session: telethon file: %w", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return Data{}, fmt.Errorf("session: telethon file: %w", err)
	}
	if !st.Mode().IsRegular() {
		return Data{}, fmt.Errorf("session: telethon file %s is not a regular file", abs)
	}
	// modernc passes names starting with "file:" to SQLite as URIs (with
	// SQLITE_OPEN_URI), so SQLite applies mode=ro and immutable=1 itself.
	// Plain names would have these parameters stripped.
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro&immutable=1"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return Data{}, fmt.Errorf("session: telethon file: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	rows, err := db.Query(`SELECT dc_id, server_address, port, auth_key FROM sessions`)
	if err != nil {
		return Data{}, fmt.Errorf("session: telethon file: %w", err)
	}
	defer rows.Close()
	var (
		d     Data
		count int
	)
	for rows.Next() {
		count++
		if count > 1 {
			return Data{}, errors.New("session: telethon file has more than one session row")
		}
		var (
			addr sql.NullString
			port sql.NullInt64
			key  []byte
		)
		if err := rows.Scan(&d.DC, &addr, &port, &key); err != nil {
			return Data{}, fmt.Errorf("session: telethon file: %w", err)
		}
		if len(key) != AuthKeySize {
			return Data{}, fmt.Errorf("session: telethon file auth key is %d bytes, want %d", len(key), AuthKeySize)
		}
		ip, err := netip.ParseAddr(addr.String)
		if err != nil {
			return Data{}, fmt.Errorf("session: telethon file has invalid server address %q", addr.String)
		}
		d.Addr = ip.Unmap().String()
		if port.Int64 >= 1 && port.Int64 <= math.MaxUint16 {
			d.Port = int(port.Int64) // otherwise 0, rejected by Validate
		}
		copy(d.AuthKey[:], key)
	}
	if err := rows.Err(); err != nil {
		return Data{}, fmt.Errorf("session: telethon file: %w", err)
	}
	if count == 0 {
		return Data{}, errors.New("session: telethon file has no session row")
	}
	if err := d.Validate(); err != nil {
		return Data{}, err
	}
	return d, nil
}

// decodeBase64URL decodes urlsafe base64 with optional padding. Any failure
// (including an oversized input) is ErrUnknownFormat. The input is never
// included in errors: it is a secret.
func decodeBase64URL(s string) ([]byte, error) {
	if len(s) > maxStringLen {
		return nil, ErrUnknownFormat
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return nil, ErrUnknownFormat
	}
	return b, nil
}

// ParseTelethonString parses a Telethon StringSession: '1' followed by
// urlsafe base64 of >B{4|16}sH256s (dc_id, IP, port, auth key).
func ParseTelethonString(s string) (Data, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "1") {
		return Data{}, fmt.Errorf("%w: not a telethon string session", ErrUnknownFormat)
	}
	b, err := decodeBase64URL(s[1:])
	if err != nil {
		return Data{}, err
	}
	var ipLen int
	switch len(b) {
	case 1 + 4 + 2 + AuthKeySize:
		ipLen = 4
	case 1 + 16 + 2 + AuthKeySize:
		ipLen = 16
	default:
		return Data{}, fmt.Errorf("%w: telethon string session decodes to %d bytes", ErrUnknownFormat, len(b))
	}
	ip, _ := netip.AddrFromSlice(b[1 : 1+ipLen])
	d := Data{
		DC:   int(b[0]),
		Addr: ip.Unmap().String(),
		Port: int(binary.BigEndian.Uint16(b[1+ipLen:])),
	}
	copy(d.AuthKey[:], b[3+ipLen:])
	if err := d.Validate(); err != nil {
		return Data{}, err
	}
	return d, nil
}

// ParsePyrogramString parses a Pyrogram session string: urlsafe base64
// (padding optional) of >BI?256sQ? (dc_id, api_id, test_mode, auth key,
// user_id, is_bot; 271 bytes), or the older >B?256sQ? (267 bytes) and
// >B?256sI? (263 bytes). The DC address comes from the production DC table.
func ParsePyrogramString(s string) (Data, error) {
	b, err := decodeBase64URL(strings.TrimSpace(s))
	if err != nil {
		return Data{}, err
	}
	var (
		d                 Data
		testByte, botByte byte
		user              uint64
	)
	switch len(b) {
	case 1 + 4 + 1 + AuthKeySize + 8 + 1: // 271
		testByte = b[5]
		copy(d.AuthKey[:], b[6:])
		user = binary.BigEndian.Uint64(b[262:])
		botByte = b[270]
	case 1 + 1 + AuthKeySize + 8 + 1: // 267
		testByte = b[1]
		copy(d.AuthKey[:], b[2:])
		user = binary.BigEndian.Uint64(b[258:])
		botByte = b[266]
	case 1 + 1 + AuthKeySize + 4 + 1: // 263
		testByte = b[1]
		copy(d.AuthKey[:], b[2:])
		user = uint64(binary.BigEndian.Uint32(b[258:]))
		botByte = b[262]
	default:
		return Data{}, fmt.Errorf("%w: pyrogram string session decodes to %d bytes", ErrUnknownFormat, len(b))
	}
	d.DC = int(b[0])
	if testByte > 1 || botByte > 1 {
		return Data{}, errors.New("session: pyrogram string session has invalid flags")
	}
	if user > math.MaxInt64 {
		return Data{}, errors.New("session: pyrogram string session has invalid user id")
	}
	d.TestMode = testByte == 1
	d.Bot = botByte == 1
	d.UserID = int64(user)
	if d.TestMode {
		return Data{}, ErrTestMode
	}
	if d.DC < 1 || d.DC > len(productionDCs) {
		return Data{}, fmt.Errorf("session: invalid DC %d", d.DC)
	}
	d.Addr, d.Port = productionDCs[d.DC-1], productionPort
	if err := d.Validate(); err != nil {
		return Data{}, err
	}
	return d, nil
}

// Parse auto-detects the session format: an existing regular file is a
// Telethon session file; otherwise the input is parsed as ParseString does.
//
// Parse is for the command line only: it opens local paths. Input from the
// web or admin API must go through ParseString, so that a request cannot
// make the server read its own files.
func Parse(input string) (Data, error) {
	if st, err := os.Stat(input); err == nil && st.Mode().IsRegular() {
		return ParseTelethonFile(input)
	}
	return ParseString(input)
}

// ParseString parses a session string, never touching the filesystem: a
// string starting with '1' is tried as a Telethon string session first;
// otherwise a Pyrogram session string. A recognized format with invalid
// content returns that error; anything else (a path included) returns
// ErrUnknownFormat. It is the parser for untrusted (web, admin) input.
func ParseString(input string) (Data, error) {
	s := strings.TrimSpace(input)
	if strings.HasPrefix(s, "1") {
		d, err := ParseTelethonString(s)
		if !errors.Is(err, ErrUnknownFormat) {
			return d, err
		}
	}
	d, err := ParsePyrogramString(s)
	if !errors.Is(err, ErrUnknownFormat) {
		return d, err
	}
	return Data{}, ErrUnknownFormat
}
