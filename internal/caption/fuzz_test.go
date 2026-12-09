package caption

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"

	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
)

func FuzzParse(f *testing.F) {
	var mk tgcrypto.MasterKey
	for i := range mk {
		mk[i] = byte(i)
	}
	f.Add("")
	f.Add("/Movies/a.mkv\n#tgd1 u=alice id=00000000000000000000000000000000 part=1/1 off=0 size=1 mt=1764670000 ph=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa enc=0")
	f.Add("#tgd1e !")

	f.Fuzz(func(t *testing.T, input string) {
		// Parsing is exposed to Telegram supplied data and must be total.
		_, _ = Parse(input, &mk)
		_, _ = Parse(input, nil)

		digest := sha256.Sum256([]byte(input))
		part := int(digest[0]%5) + 1
		m := Meta{
			Path:        "/fuzz/" + hex.EncodeToString(digest[:12]),
			User:        hex.EncodeToString(digest[:8]),
			ID:          hex.EncodeToString(digest[:16]),
			Part:        part,
			Parts:       5,
			Offset:      int64(part-1) * 4096,
			Size:        5 * 4096,
			MTime:       int64(binary.BigEndian.Uint64(digest[2:10])), // any int64, negative included
			PartHash:    hex.EncodeToString(digest[:]),
			ContentHash: hex.EncodeToString(digest[:]),
			Encrypted:   digest[1]&1 != 0,
		}
		for _, mode := range []Mode{Plain, Encrypted} {
			caption, err := Encode(m, mode, &mk)
			if err != nil {
				t.Fatalf("Encode(%v): %v", mode, err)
			}
			got, err := Parse(caption, &mk)
			if err != nil {
				t.Fatalf("Parse(Encode(%v)): %v", mode, err)
			}
			want := m
			if mode == Plain && m.Encrypted {
				// Plain captions deliberately omit the content hash of encrypted data.
				want.ContentHash = ""
			}
			if got != want {
				t.Fatalf("round trip in %v: got %+v, want %+v", mode, got, want)
			}
		}
	})
}
