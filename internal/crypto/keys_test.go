package crypto

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

var testKDF = KDFParams{Time: 1, MemoryKiB: 8192, Threads: 1}

func TestVaultWrapUnwrap(t *testing.T) {
	mk := mustMasterKey(t)
	v, err := WrapMasterKey(mk, "correct horse", testKDF)
	if err != nil {
		t.Fatalf("WrapMasterKey: %v", err)
	}
	s := v.Encode()
	if !strings.HasPrefix(s, "#tgdvault1 ") {
		t.Fatalf("encoded vault missing prefix: %q", s)
	}
	if strings.ContainsAny(s[len("#tgdvault1 "):], "+/= ") {
		t.Fatalf("encoded vault is not unpadded base64url: %q", s)
	}
	v2, err := DecodeVaultBlob(s)
	if err != nil {
		t.Fatalf("DecodeVaultBlob: %v", err)
	}
	got, err := UnwrapMasterKey(v2, "correct horse")
	if err != nil {
		t.Fatalf("UnwrapMasterKey: %v", err)
	}
	if got != mk {
		t.Fatal("unwrapped key differs")
	}
	if _, err := UnwrapMasterKey(v2, "wrong horse"); err == nil {
		t.Fatal("wrong passphrase accepted")
	}
}

func TestVaultSaltIsRandomPerWrap(t *testing.T) {
	mk := mustMasterKey(t)
	a, err := WrapMasterKey(mk, "pw", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	b, err := WrapMasterKey(mk, "pw", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.KDF.Salt) != 16 {
		t.Fatalf("generated salt length %d, want 16", len(a.KDF.Salt))
	}
	if string(a.KDF.Salt) == string(b.KDF.Salt) {
		t.Fatal("two wraps reused the same salt")
	}
}

func TestVaultParamTamperDetected(t *testing.T) {
	// Editing a stored KDF param (here Time) must make unwrap fail rather than
	// yield a key. Note this does not isolate the AAD binding: Time also changes
	// the derived KEK, so the wrong KEK alone would already make Open fail.
	mk := mustMasterKey(t)
	v, err := WrapMasterKey(mk, "pw", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	v.KDF.Time = 2
	if _, err := UnwrapMasterKey(v, "pw"); err == nil {
		t.Fatal("tampered KDF params accepted")
	}
}

func TestDecodeVaultBlobRejectsMalformed(t *testing.T) {
	mk := mustMasterKey(t)
	v, err := WrapMasterKey(mk, "pw", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	good := v.Encode()
	huge := v
	huge.KDF.MemoryKiB = 1 << 31
	for name, s := range map[string]string{
		"no prefix":   strings.TrimPrefix(good, "#tgdvault1 "),
		"bad base64":  good + "!",
		"truncated":   good[:len(good)-4],
		"extra bytes": good + "AAAA",
		"huge memory": huge.Encode(),
	} {
		if _, err := DecodeVaultBlob(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMasterKeyNotPrinted(t *testing.T) {
	mk := mustMasterKey(t)
	hex := fmt.Sprintf("%x", [32]byte(mk))
	for _, verb := range []string{"%v", "%s", "%x", "%+v", "%#v"} {
		if out := fmt.Sprintf(verb, mk); strings.Contains(out, hex) || strings.Contains(out, fmt.Sprint([32]byte(mk))) {
			t.Errorf("%s leaks key material: %q", verb, out)
		}
	}
}

func TestVaultKDFCapsRejectedBeforeArgon2(t *testing.T) {
	// A planted vault message must not be able to make the server run an
	// expensive Argon2 derivation. Params just over each cap are rejected by
	// DecodeVaultBlob and by UnwrapMasterKey with ErrInvalidKDFParams, which is
	// returned before any key derivation (a derivation would end in
	// ErrWrongPassphrase instead).
	mk := mustMasterKey(t)
	v, err := WrapMasterKey(mk, "pw", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*KDFParams){
		"memory": func(p *KDFParams) { p.MemoryKiB = 1<<20 + 1 },
		"time":   func(p *KDFParams) { p.Time = 17 },
		"threads": func(p *KDFParams) {
			p.Threads = 17
			p.MemoryKiB = 8 * 17
		},
	}
	for name, mutate := range cases {
		bad := v
		bad.KDF.Salt = append([]byte(nil), v.KDF.Salt...)
		mutate(&bad.KDF)
		if _, err := DecodeVaultBlob(bad.Encode()); !errors.Is(err, ErrInvalidKDFParams) {
			t.Errorf("%s: DecodeVaultBlob err = %v, want ErrInvalidKDFParams", name, err)
		}
		if _, err := UnwrapMasterKey(bad, "pw"); !errors.Is(err, ErrInvalidKDFParams) {
			t.Errorf("%s: UnwrapMasterKey err = %v, want ErrInvalidKDFParams", name, err)
		}
		if _, err := WrapMasterKey(mk, "pw", bad.KDF); !errors.Is(err, ErrInvalidKDFParams) {
			t.Errorf("%s: WrapMasterKey accepted params it could not later unwrap: %v", name, err)
		}
	}
	// The production defaults must stay within the caps.
	if _, err := DecodeVaultBlob(VaultBlob{Version: VaultVersion, KDF: KDFParams{
		Salt: v.KDF.Salt, Time: DefaultKDFTime, MemoryKiB: DefaultKDFMemoryKiB, Threads: DefaultKDFThreads,
	}, Wrapped: make([]byte, 48)}.Encode()); err != nil {
		t.Errorf("default params rejected: %v", err)
	}
}

func TestDecodeVaultBlobTrimsWhitespace(t *testing.T) {
	// Blobs are copied out of Telegram messages, which often carry surrounding
	// whitespace or a trailing newline.
	mk := mustMasterKey(t)
	v, err := WrapMasterKey(mk, "pw", testKDF)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := DecodeVaultBlob("  \n" + v.Encode() + "\r\n ")
	if err != nil {
		t.Fatalf("DecodeVaultBlob: %v", err)
	}
	if got, err := UnwrapMasterKey(v2, "pw"); err != nil || got != mk {
		t.Fatalf("unwrap after trim: %v", err)
	}
}
