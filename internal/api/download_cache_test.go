//go:build linux

package api

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/chunkcache"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

type windowStorage struct {
	tg.Storage
	read func() ([]byte, error)
}

func (s windowStorage) ReadRange(context.Context, tg.AccountID, tg.MessageRef, int64, int) ([]byte, error) {
	return s.read()
}

func TestDownloadCacheIsolatesWindows(t *testing.T) {
	cache, err := chunkcache.Open(filepath.Join(t.TempDir(), "cache"), 8<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	payload := bytes.Repeat([]byte{7}, tg.MaxReadLimit)
	reader := downloadReader{
		ctx: t.Context(), diskCache: cache, owner: 1, uid: "file-uid",
		parts: []downloadPart{{
			size: 2 * tg.MaxReadLimit, stored: 2 * tg.MaxReadLimit, hash: "part hash",
			ref: tg.MessageRef{Channel: 10, MessageID: 20}, readers: []tg.AccountID{1},
		}},
		storage: windowStorage{read: func() ([]byte, error) { return payload, nil }},
	}
	if raw, err := reader.fetchWindow(reader.ctx, 0, 0); err != nil || !bytes.Equal(raw, payload) {
		t.Fatalf("could not warm the window: %v", err)
	}
	reader.storage = windowStorage{read: func() ([]byte, error) { return nil, tg.ErrNotFound }}
	if raw, err := reader.fetchWindow(reader.ctx, 0, 0); err != nil || !bytes.Equal(raw, payload) {
		t.Fatalf("unchanged window did not hit: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*downloadReader) int64
	}{
		{"owner", func(r *downloadReader) int64 { r.owner++; return 0 }},
		{"file", func(r *downloadReader) int64 { r.uid = "new-file"; return 0 }},
		{"channel", func(r *downloadReader) int64 { r.parts[0].ref.Channel++; return 0 }},
		{"message", func(r *downloadReader) int64 { r.parts[0].ref.MessageID++; return 0 }},
		{"part version", func(r *downloadReader) int64 { r.parts[0].hash = "new hash"; return 0 }},
		{"encryption header", func(r *downloadReader) int64 { r.headerHash[0] = 1; return 0 }},
		{"window offset", func(*downloadReader) int64 { return tg.MaxReadLimit }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := downloadReader{ctx: reader.ctx, storage: reader.storage, diskCache: reader.diskCache, owner: reader.owner, uid: reader.uid, headerHash: reader.headerHash}
			changed.parts = append([]downloadPart(nil), reader.parts...)
			offset := tc.change(&changed)
			if data, err := changed.fetchWindow(changed.ctx, 0, offset); data != nil || !errors.Is(err, tg.ErrNotFound) {
				t.Fatalf("changed identity served cached data: %d bytes, %v", len(data), err)
			}
		})
	}
	reader.parts[0].readers = nil
	if _, err := reader.fetchWindow(reader.ctx, 0, 0); !errors.Is(err, tg.ErrForbidden) {
		t.Fatalf("cache bypassed channel access check: %v", err)
	}
}

func TestDownloadCacheRequiresSuccessfulCompleteReads(t *testing.T) {
	cache, err := chunkcache.Open(filepath.Join(t.TempDir(), "cache"), 1<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	content := []byte("test document")
	reader := downloadReader{
		ctx: t.Context(), diskCache: cache, owner: 1, uid: "file-uid",
		parts: []downloadPart{{
			size: int64(len(content)), stored: int64(len(content)), hash: "part hash",
			ref: tg.MessageRef{Channel: 10, MessageID: 20}, readers: []tg.AccountID{1},
		}},
	}
	reader.storage = windowStorage{read: func() ([]byte, error) { return content[:1], nil }}
	_, _ = reader.fetchWindow(reader.ctx, 0, 0)
	reader.storage = windowStorage{read: func() ([]byte, error) { return content, tg.ErrForbidden }}
	_, _ = reader.fetchWindow(reader.ctx, 0, 0)
	ctx, cancel := context.WithCancel(t.Context())
	reader.ctx = ctx
	reader.storage = windowStorage{read: func() ([]byte, error) {
		cancel()
		return content, nil
	}}
	_, _ = reader.fetchWindow(reader.ctx, 0, 0)
	reader.ctx = t.Context()
	reader.storage = windowStorage{read: func() ([]byte, error) { return nil, tg.ErrNotFound }}
	if data, err := reader.fetchWindow(reader.ctx, 0, 0); data != nil || !errors.Is(err, tg.ErrNotFound) {
		t.Fatalf("incomplete, failed, or canceled fetch was cached: %q, %v", data, err)
	}
}
