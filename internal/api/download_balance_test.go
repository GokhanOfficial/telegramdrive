package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func TestReadBalancer(t *testing.T) {
	var b readBalancer
	readers := []tg.AccountID{1, 2, 9} // 9 is a user session
	take := func() tg.AccountID { return readers[b.take(readers, 2)] }
	var got []tg.AccountID
	for range 2*readsPerAccount + 2 {
		got = append(got, take())
	}
	// The second bot joins once the first is busy; then they share.
	if want := []tg.AccountID{1, 1, 1, 1, 2, 2, 2, 2, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("readers = %v, want %v", got, want)
	}
	for _, id := range got {
		b.release(id)
	}
	if len(b.active) != 0 {
		t.Fatalf("reads left over: %v", b.active)
	}
	for range readsPerAccount + 1 {
		if i := b.take(readers[2:], 0); i != 0 {
			t.Fatalf("user session index = %d", i)
		}
	}
}

// failingStorage fails every read of the accounts in down.
type failingStorage struct {
	tg.Storage
	down map[tg.AccountID]bool
	mu   sync.Mutex
	used []tg.AccountID
}

func (s *failingStorage) ReadRange(_ context.Context, id tg.AccountID, _ tg.MessageRef, _ int64, limit int) ([]byte, error) {
	s.mu.Lock()
	s.used = append(s.used, id)
	s.mu.Unlock()
	if s.down[id] {
		return nil, errors.New("offline")
	}
	return bytes.Repeat([]byte{7}, limit), nil
}

func TestDownloadFallsBackToEveryReader(t *testing.T) {
	const size = tg.MaxReadLimit
	var balance readBalancer
	for range readsPerAccount {
		balance.take([]tg.AccountID{1}, 1) // the first bot is busy
	}
	storage := &failingStorage{down: map[tg.AccountID]bool{1: true, 2: true}}
	r := &downloadReader{ctx: t.Context(), storage: storage, reads: &balance, size: size,
		parts: []downloadPart{{size: size, stored: size, readers: []tg.AccountID{1, 2, 9}, bots: 2}}}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil || len(data) != size {
		t.Fatalf("read %d bytes, %v", len(data), err)
	}
	if want := []tg.AccountID{2, 1, 9}; !slices.Equal(storage.used, want) {
		t.Fatalf("readers = %v, want %v", storage.used, want)
	}
	if r.parts[0].readers[0] != 1 || len(r.parts[0].readers) != 3 || balance.active[1] != readsPerAccount || len(balance.active) != 1 {
		t.Fatalf("reader state changed: %v, active %v", r.parts[0].readers, balance.active)
	}
}
