package gotd

import (
	"bytes"
	"context"
	"crypto/sha1"
	"testing"

	tdsession "github.com/gotd/td/session"

	"github.com/GokhanOfficial/telegramdrive/internal/tg/session"
)

func TestToGotdLoadsInGotd(t *testing.T) {
	var key [session.AuthKeySize]byte
	for i := range key {
		key[i] = byte(i % 256)
	}
	sum := sha1.Sum(key[:])
	wantID := sum[12:] // auth_key_id: low 64 bits of SHA1(auth_key)

	for _, c := range []struct {
		d        session.Data
		wantAddr string
	}{
		{session.Data{DC: 4, Addr: "149.154.167.91", Port: 443, AuthKey: key, UserID: 7_000_000_001}, "149.154.167.91:443"},
		{session.Data{DC: 2, Addr: "2001:67c:4e8:f002::a", Port: 443, AuthKey: key, UserID: 55, Bot: true}, "[2001:67c:4e8:f002::a]:443"},
	} {
		js, err := ToGotd(c.d)
		if err != nil {
			t.Fatalf("ToGotd: %v", err)
		}
		storage := new(tdsession.StorageMemory)
		if err := storage.StoreSession(context.Background(), js); err != nil {
			t.Fatal(err)
		}
		got, err := (&tdsession.Loader{Storage: storage}).Load(context.Background())
		if err != nil {
			t.Fatalf("gotd Load: %v", err)
		}
		if got.DC != c.d.DC || got.Addr != c.wantAddr || !bytes.Equal(got.AuthKey, key[:]) {
			t.Fatalf("gotd loaded DC=%d Addr=%q keyOK=%v", got.DC, got.Addr, bytes.Equal(got.AuthKey, key[:]))
		}
		if !bytes.Equal(got.AuthKeyID, wantID) {
			t.Fatalf("AuthKeyID = %x, want %x", got.AuthKeyID, wantID)
		}
		if got.UserID != c.d.UserID || got.Bot != c.d.Bot {
			t.Fatalf("gotd loaded UserID=%d Bot=%v, want %d %v", got.UserID, got.Bot, c.d.UserID, c.d.Bot)
		}
	}

	if _, err := ToGotd(session.Data{DC: 4, Addr: "149.154.167.91", Port: 443}); err == nil {
		t.Fatal("ToGotd accepted a session without an auth key")
	}
}
