// Package caption encodes and parses the self-describing caption attached to
// every stored Telegram message (spec §7.2). A caption carries the file's full
// path and a versioned machine line, so the whole drive can be rebuilt from
// Telegram without the database:
//
//	/Movies/Interstellar.2014.2160p.mkv
//	#tgd1 u=alice id=7f3a… part=1/30 off=0 size=62597101568 mt=1764670000 ph=<hash> ch=<hash> enc=1
//
// In encrypted caption mode both lines are sealed with the master key and the
// caption becomes "#tgd1e " + base64url(nonce ‖ ciphertext).
//
// Telegram limits captions to 1024 UTF-16 code units. Paths have one limit
// for both modes (MaxPathLen, in UTF-8 bytes): the budget of the stricter
// (encrypted) mode, so a path accepted once stays encodable when the caption
// mode changes.
//
// Only file parts have messages: zero-byte files and empty folders have no
// Telegram message and therefore no caption, so they exist only in the
// database and are not restored by recovery from captions.
package caption

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"golang.org/x/crypto/chacha20poly1305"
)

// Mode selects how a caption is written.
type Mode int

const (
	// Plain writes the path and machine line as readable text.
	Plain Mode = iota
	// Encrypted seals the plain form with the master key.
	Encrypted
)

func (m Mode) String() string {
	switch m {
	case Plain:
		return "plain"
	case Encrypted:
		return "encrypted"
	}
	return fmt.Sprintf("Mode(%d)", int(m))
}

// CaptionLimit is Telegram's caption limit in UTF-16 code units.
const CaptionLimit = 1024

// MaxNameLen is the maximum length of one path component in UTF-8 bytes.
const MaxNameLen = 255

// Bounds on machine-line values. They define the worst-case machine line from
// which MaxPathLen is derived, so Encode enforces them.
const (
	MaxUserLen = 32   // bytes
	MaxIDLen   = 32   // bytes
	MaxHashLen = 64   // bytes, for ph and ch
	MaxParts   = 9999 // parts per file
)

// Worst-case length used for off, size and mt when deriving MaxPathLen: the
// longest int64 in decimal ("-9223372036854775808").
const worstNumberDigits = 20

const (
	plainVersion    = "#tgd1"
	encryptedPrefix = "#tgd1e "
	encryptedAAD    = "tgd1e"
	sealedOverhead  = chacha20poly1305.NonceSizeX + tgcrypto.TagSize
	captionLines    = 2 // path line + machine line
	editedKey       = " ed="
)

// Meta is the information carried by one caption.
type Meta struct {
	Path        string // absolute file path
	User        string // owner username
	ID          string // file id, shared by all parts of the file
	Part, Parts int    // 1-based part index and total part count
	Offset      int64  // plain offset of this part within the file
	Size        int64  // plain size of the whole file
	MTime       int64  // file modification time, Unix seconds (UTC)
	// PartHash (ph) identifies this part's stored bytes: BLAKE3-256 over the
	// concatenated BLAKE3-256 digests of the stored bytes of each 8 MiB
	// plaintext segment of the part (sealed blocks when encrypted, with the
	// file header counted in part 1's first segment). See
	// contenthash.PartHash; hex-encoded.
	PartHash                  string
	ContentHash               string // content hash of the whole file; optional
	Encrypted                 bool   // file contents are encrypted
	Starred, Archived, Hidden bool
	// Edited (ed) is the Unix time of a caption edit; 0 omits it. Telegram
	// ignores an edit that changes nothing and keeps the old edit date, but
	// recovery takes the newest caption at a path as the live file. Only
	// Plain captions carry it, since encrypted ones always differ, and Parse
	// ignores it. Persisted digests of Meta rely on omitempty.
	Edited int64 `json:",omitempty"`
}

var (
	// ErrNameInvalid reports an invalid path component.
	ErrNameInvalid = errors.New("caption: invalid name")
	// ErrPathInvalid reports a path that is not absolute and normalized.
	ErrPathInvalid = errors.New("caption: invalid path")
	// ErrPathTooLong reports a path over MaxPathLen; the concrete error is a
	// *PathTooLongError carrying the limit.
	ErrPathTooLong = errors.New("caption: path too long")
	// ErrMetaInvalid reports a Meta value that cannot be encoded or a parsed
	// value that is out of range.
	ErrMetaInvalid = errors.New("caption: invalid metadata")
	// ErrMalformed reports a caption that is not a TelegramDrive caption.
	ErrMalformed = errors.New("caption: malformed caption")
	// ErrKeyRequired reports an encrypted caption handled without a key.
	ErrKeyRequired = errors.New("caption: master key required")
	// ErrDecrypt reports an encrypted caption that fails authentication.
	ErrDecrypt = errors.New("caption: decryption failed")
)

// PathTooLongError is returned (wrapped as ErrPathTooLong) when a path does
// not fit the caption budget.
type PathTooLongError struct {
	Len   int // path length in UTF-8 bytes
	Limit int // MaxPathLen()
}

func (e *PathTooLongError) Error() string {
	return fmt.Sprintf("caption: path too long: %d bytes, limit %d", e.Len, e.Limit)
}

func (e *PathTooLongError) Unwrap() error { return ErrPathTooLong }

// machineFields are the machine-line values as tokens. Encode and the
// worst-case computation share the formatter so they cannot drift apart.
type machineFields struct {
	user, id, part, off, size, mt, ph, ch, enc, flags, edited string
}

func (f machineFields) line() string {
	var b strings.Builder
	b.WriteString(plainVersion)
	b.WriteString(" u=" + f.user)
	b.WriteString(" id=" + f.id)
	b.WriteString(" part=" + f.part)
	b.WriteString(" off=" + f.off)
	b.WriteString(" size=" + f.size)
	b.WriteString(" mt=" + f.mt)
	b.WriteString(" ph=" + f.ph)
	if f.ch != "" {
		b.WriteString(" ch=" + f.ch)
	}
	b.WriteString(" enc=" + f.enc)
	if f.flags != "" {
		b.WriteString(" f=" + f.flags)
	}
	if f.edited != "" {
		b.WriteString(editedKey + f.edited)
	}
	return b.String()
}

func worstCaseMachineLine() string {
	return machineFields{
		user:  strings.Repeat("u", MaxUserLen),
		id:    strings.Repeat("f", MaxIDLen),
		part:  strconv.Itoa(MaxParts) + "/" + strconv.Itoa(MaxParts),
		off:   strings.Repeat("9", worstNumberDigits),
		size:  strings.Repeat("9", worstNumberDigits),
		mt:    strings.Repeat("9", worstNumberDigits),
		ph:    strings.Repeat("f", MaxHashLen),
		ch:    strings.Repeat("f", MaxHashLen),
		enc:   "1",
		flags: "sah",
	}.line()
}

var maxPathLen = computeMaxPathLen()

// computeMaxPathLen returns the largest path length in UTF-8 bytes that fits
// next to the worst-case machine line in both modes. A path's UTF-16 length
// never exceeds its UTF-8 length, so a byte limit bounds plain captions too.
func computeMaxPathLen() int {
	// The machine line is ASCII, so its byte and UTF-16 lengths are equal.
	overhead := len("\n") + len(worstCaseMachineLine())
	plainLimit := CaptionLimit - overhead - len(editedKey) - worstNumberDigits
	// The sealed caption is ASCII. Find the largest plain form (in UTF-8
	// bytes) whose sealed, base64url-encoded form still fits.
	budget := CaptionLimit - len(encryptedPrefix)
	plain := 0
	for base64.RawURLEncoding.EncodedLen(sealedOverhead+plain+1) <= budget {
		plain++
	}
	return min(plainLimit, plain-overhead)
}

// MaxPathLen returns the longest path, in UTF-8 bytes, that fits a caption
// in either mode.
func MaxPathLen() int { return maxPathLen }

// MaxStoredPathLen is the path limit before the optional flags field.
// Keep existing paths accessible even when they exceed the new-write budget.
const MaxStoredPathLen = 413

// ValidateName checks one path component: non-empty, valid UTF-8, no '/',
// ASCII controls, or line and paragraph separators, not "." or "..",
// and at most MaxNameLen bytes.
func ValidateName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: empty", ErrNameInvalid)
	case name == "." || name == "..":
		return fmt.Errorf("%w: %q", ErrNameInvalid, name)
	case len(name) > MaxNameLen:
		return fmt.Errorf("%w: %d bytes, limit %d", ErrNameInvalid, len(name), MaxNameLen)
	case !utf8.ValidString(name):
		return fmt.Errorf("%w: not valid UTF-8", ErrNameInvalid)
	}
	for _, r := range name {
		if r == '/' {
			return fmt.Errorf("%w: contains '/'", ErrNameInvalid)
		}
		if r <= 0x1f || r == 0x7f {
			return fmt.Errorf("%w: contains control character %U", ErrNameInvalid, r)
		}
		// Keep the caption path on one line. Allow the other C1 code points
		// so names from legacy archives can be stored verbatim.
		if r == '\u0085' || unicode.In(r, unicode.Zl, unicode.Zp) {
			return fmt.Errorf("%w: contains line or paragraph separator %U", ErrNameInvalid, r)
		}
	}
	return nil
}

// validatePathShape checks that path is absolute and normalized: a '/'
// followed by one or more valid names separated by single slashes. The root
// "/" is a directory, not a file path, and is rejected.
func validatePathShape(path string) error {
	rest, ok := strings.CutPrefix(path, "/")
	if !ok {
		return fmt.Errorf("%w: %q is not absolute", ErrPathInvalid, path)
	}
	if rest == "" {
		return fmt.Errorf("%w: root is not a file path", ErrPathInvalid)
	}
	for name := range strings.SplitSeq(rest, "/") {
		if name == "" {
			return fmt.Errorf("%w: %q has an empty component", ErrPathInvalid, path)
		}
		if err := ValidateName(name); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePath checks that path is absolute, normalized and at most
// MaxPathLen UTF-8 bytes, so it fits a caption in either mode.
func ValidatePath(path string) error {
	return validatePath(path, maxPathLen)
}

// ValidateStoredPath permits paths already accepted by earlier versions.
func ValidateStoredPath(path string) error {
	return validatePath(path, MaxStoredPathLen)
}

func validatePath(path string, limit int) error {
	if err := validatePathShape(path); err != nil {
		return err
	}
	if len(path) > limit {
		return &PathTooLongError{Len: len(path), Limit: limit}
	}
	return nil
}

// validToken checks a machine-line value: non-empty, at most max bytes, valid
// UTF-8, no whitespace, control characters or '='.
func validToken(key, v string, max int) error {
	if v == "" {
		return fmt.Errorf("%w: %s is empty", ErrMetaInvalid, key)
	}
	if len(v) > max {
		return fmt.Errorf("%w: %s is %d bytes, limit %d", ErrMetaInvalid, key, len(v), max)
	}
	if !utf8.ValidString(v) {
		return fmt.Errorf("%w: %s is not valid UTF-8", ErrMetaInvalid, key)
	}
	if strings.ContainsFunc(v, func(r rune) bool { return r == '=' || unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("%w: %s %q contains whitespace, a control character or '='", ErrMetaInvalid, key, v)
	}
	return nil
}

// validateValues checks every field except the path.
func validateValues(m Meta) error {
	if err := validToken("u", m.User, MaxUserLen); err != nil {
		return err
	}
	if err := validToken("id", m.ID, MaxIDLen); err != nil {
		return err
	}
	if err := validToken("ph", m.PartHash, MaxHashLen); err != nil {
		return err
	}
	if m.ContentHash != "" {
		if err := validToken("ch", m.ContentHash, MaxHashLen); err != nil {
			return err
		}
	}
	if m.Parts < 1 || m.Parts > MaxParts || m.Part < 1 || m.Part > m.Parts {
		return fmt.Errorf("%w: part %d/%d", ErrMetaInvalid, m.Part, m.Parts)
	}
	if m.Size < 0 || m.Offset < 0 || m.Offset > m.Size {
		return fmt.Errorf("%w: off=%d size=%d", ErrMetaInvalid, m.Offset, m.Size)
	}
	return nil
}

// Encode returns the caption for m. mk is required for Encrypted mode.
//
// In Plain mode the content hash of an encrypted file is omitted, because it
// would identify the plaintext (spec §7.2); it is kept in Encrypted mode.
func Encode(m Meta, mode Mode, mk *tgcrypto.MasterKey) (string, error) {
	if err := ValidatePath(m.Path); err != nil {
		return "", err
	}
	return encode(m, mode, mk, maxPathLen)
}

// EncodeStored re-encodes previously accepted paths. Actual file sizes and
// offsets use fewer digits than the int64 worst case used for new paths.
func EncodeStored(m Meta, mode Mode, mk *tgcrypto.MasterKey) (string, error) {
	if err := ValidateStoredPath(m.Path); err != nil {
		return "", err
	}
	return encode(m, mode, mk, MaxStoredPathLen)
}

func encode(m Meta, mode Mode, mk *tgcrypto.MasterKey, pathLimit int) (string, error) {
	if mode != Plain && mode != Encrypted {
		return "", fmt.Errorf("caption: unknown mode %v", mode)
	}
	if err := validateValues(m); err != nil {
		return "", err
	}
	f := machineFields{
		user: m.User,
		id:   m.ID,
		part: strconv.Itoa(m.Part) + "/" + strconv.Itoa(m.Parts),
		off:  strconv.FormatInt(m.Offset, 10),
		size: strconv.FormatInt(m.Size, 10),
		mt:   strconv.FormatInt(m.MTime, 10),
		ph:   m.PartHash,
		ch:   m.ContentHash,
		enc:  "0",
	}
	if m.Starred {
		f.flags += "s"
	}
	if m.Archived {
		f.flags += "a"
	}
	if m.Hidden {
		f.flags += "h"
	}
	if mode == Plain && m.Edited != 0 {
		f.edited = strconv.FormatInt(m.Edited, 10)
	}
	if m.Encrypted {
		f.enc = "1"
		if mode == Plain {
			f.ch = ""
		}
	}
	plain := m.Path + "\n" + f.line()
	if mode == Plain {
		return plain, nil
	}
	if mk == nil {
		return "", ErrKeyRequired
	}
	if len(encryptedPrefix)+base64.RawURLEncoding.EncodedLen(sealedOverhead+len(plain)) > CaptionLimit {
		return "", &PathTooLongError{Len: len(m.Path), Limit: pathLimit}
	}
	return seal(plain, mk)
}

func seal(plain string, mk *tgcrypto.MasterKey) (string, error) {
	aead, err := chacha20poly1305.NewX(mk[:])
	if err != nil {
		return "", fmt.Errorf("caption: %w", err)
	}
	buf := make([]byte, aead.NonceSize(), sealedOverhead+len(plain))
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("caption: nonce: %w", err)
	}
	buf = aead.Seal(buf, buf, []byte(plain), []byte(encryptedAAD))
	return encryptedPrefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

func unseal(payload string, mk *tgcrypto.MasterKey) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", fmt.Errorf("%w: bad base64: %v", ErrMalformed, err)
	}
	if len(raw) < sealedOverhead {
		return "", fmt.Errorf("%w: sealed payload too short", ErrMalformed)
	}
	aead, err := chacha20poly1305.NewX(mk[:])
	if err != nil {
		return "", fmt.Errorf("caption: %w", err)
	}
	nonce, sealed := raw[:aead.NonceSize()], raw[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, sealed, []byte(encryptedAAD))
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

// Parse decodes a caption produced by Encode. Encrypted captions need mk.
// Trailing whitespace (Telegram strips it) and "\r\n" line endings are
// tolerated; unknown machine-line keys are ignored for forward compatibility.
func Parse(caption string, mk *tgcrypto.MasterKey) (Meta, error) {
	caption = strings.TrimRightFunc(caption, unicode.IsSpace)
	if payload, ok := strings.CutPrefix(caption, encryptedPrefix); ok {
		if mk == nil {
			return Meta{}, ErrKeyRequired
		}
		plain, err := unseal(strings.TrimSpace(payload), mk)
		if err != nil {
			return Meta{}, err
		}
		return parsePlain(plain)
	}
	return parsePlain(caption)
}

func parsePlain(caption string) (Meta, error) {
	lines := strings.Split(caption, "\n")
	if len(lines) != captionLines {
		return Meta{}, fmt.Errorf("%w: want %d lines, got %d", ErrMalformed, captionLines, len(lines))
	}
	path := strings.TrimSuffix(lines[0], "\r")
	if err := validatePathShape(path); err != nil {
		return Meta{}, err
	}
	fields := strings.Fields(lines[1])
	if len(fields) == 0 || fields[0] != plainVersion {
		return Meta{}, fmt.Errorf("%w: no %s machine line", ErrMalformed, plainVersion)
	}
	kv := make(map[string]string, len(fields)-1)
	for _, tok := range fields[1:] {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || k == "" {
			return Meta{}, fmt.Errorf("%w: bad token %q", ErrMalformed, tok)
		}
		if _, dup := kv[k]; dup {
			return Meta{}, fmt.Errorf("%w: duplicate key %q", ErrMalformed, k)
		}
		kv[k] = v
	}
	for _, k := range []string{"u", "id", "part", "off", "size", "mt", "ph", "enc"} {
		if _, ok := kv[k]; !ok {
			return Meta{}, fmt.Errorf("%w: missing key %q", ErrMalformed, k)
		}
	}

	m := Meta{Path: path, User: kv["u"], ID: kv["id"], PartHash: kv["ph"], ContentHash: kv["ch"]}
	if flags, ok := kv["f"]; ok {
		if flags == "" {
			return Meta{}, fmt.Errorf("%w: f is empty", ErrMetaInvalid)
		}
		for _, flag := range flags {
			switch {
			case flag == 's' && !m.Starred:
				m.Starred = true
			case flag == 'a' && !m.Archived:
				m.Archived = true
			case flag == 'h' && !m.Hidden:
				m.Hidden = true
			default:
				return Meta{}, fmt.Errorf("%w: invalid or repeated flag %q", ErrMalformed, flag)
			}
		}
	}
	if _, ok := kv["ch"]; ok && m.ContentHash == "" {
		return Meta{}, fmt.Errorf("%w: ch is empty", ErrMetaInvalid)
	}
	p, n, ok := strings.Cut(kv["part"], "/")
	if !ok {
		return Meta{}, fmt.Errorf("%w: part %q", ErrMalformed, kv["part"])
	}
	var err error
	if m.Part, err = strconv.Atoi(p); err != nil {
		return Meta{}, fmt.Errorf("%w: part %q", ErrMalformed, kv["part"])
	}
	if m.Parts, err = strconv.Atoi(n); err != nil {
		return Meta{}, fmt.Errorf("%w: part %q", ErrMalformed, kv["part"])
	}
	if m.Offset, err = strconv.ParseInt(kv["off"], 10, 64); err != nil {
		return Meta{}, fmt.Errorf("%w: off %q", ErrMalformed, kv["off"])
	}
	if m.Size, err = strconv.ParseInt(kv["size"], 10, 64); err != nil {
		return Meta{}, fmt.Errorf("%w: size %q", ErrMalformed, kv["size"])
	}
	if m.MTime, err = strconv.ParseInt(kv["mt"], 10, 64); err != nil {
		return Meta{}, fmt.Errorf("%w: mt %q", ErrMalformed, kv["mt"])
	}
	switch kv["enc"] {
	case "0":
	case "1":
		m.Encrypted = true
	default:
		return Meta{}, fmt.Errorf("%w: enc %q", ErrMalformed, kv["enc"])
	}
	if err := validateValues(m); err != nil {
		return Meta{}, err
	}
	return m, nil
}

// UnhashedPart marks a single plaintext document copied within Telegram.
// Telegram does not supply BLAKE3 hashes for existing documents.
const UnhashedPart = "unhashed"
