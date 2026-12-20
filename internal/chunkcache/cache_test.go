//go:build linux

package chunkcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func chunkKey(s string) [32]byte { return sha256.Sum256([]byte(s)) }

func TestRestartReclaimsPartialsAndEnforcesNewCap(t *testing.T) {
	dir, block := testCacheDir(t)
	c, err := Open(dir, 2*block, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{1}, int(block)-sha256.Size)
	first, second := chunkKey("first"), chunkKey("second")
	c.Put(t.Context(), first, payload)
	c.Put(t.Context(), second, payload)
	if _, err := Open(dir, 2*block, 0); err == nil {
		t.Fatal("a second cache opened the same directory")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".partial"), payload[:200], 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Open(dir, block, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	a, b := c.Get(t.Context(), first, len(payload)), c.Get(t.Context(), second, len(payload))
	if len(a)+len(b) != len(payload) || !bytes.Equal(append(a, b...), payload) {
		t.Fatalf("expected exactly one intact cached window after restart, got %d and %d bytes", len(a), len(b))
	}
	if _, err := os.Stat(filepath.Join(dir, ".partial")); !os.IsNotExist(err) {
		t.Fatalf("partial from previous process remains: %v", err)
	}
}

func TestConcurrentWritesRespectCap(t *testing.T) {
	dir, block := testCacheDir(t)
	windowSize, capBytes := int(block)-sha256.Size, 3*block
	c, err := Open(dir, capBytes, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	payload := bytes.Repeat([]byte{2}, windowSize)
	var writers sync.WaitGroup
	for i := range 32 {
		writers.Go(func() {
			key := chunkKey(fmt.Sprint(i % 16))
			c.Put(t.Context(), key, payload)
			if got := c.Get(t.Context(), key, windowSize); got != nil && !bytes.Equal(got, payload) {
				t.Error("read returned partial data")
			}
		})
	}
	writers.Wait()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != int64(windowSize+sha256.Size) {
			t.Fatalf("unexpected file size %d", info.Size())
		}
		total += info.Size()
	}
	if total <= 0 || total > capBytes || len(files) != 3 {
		t.Fatalf("unexpected accounting: %d entries, %d bytes", len(files), total)
	}
}

func TestLowSpaceAndCancellationBypassWrites(t *testing.T) {
	dir, block := testCacheDir(t)
	c, err := Open(dir, 8*block, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	payload := bytes.Repeat([]byte{3}, 4096)
	previous, next := chunkKey("previous"), chunkKey("next")
	c.Put(t.Context(), previous, payload)
	c.minFree = 1 << 62
	c.Put(t.Context(), next, payload)
	if got := c.Get(t.Context(), next, len(payload)); got != nil {
		t.Fatal("cached a window without enough free space")
	}
	c.minFree = 0
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.Put(ctx, next, payload)
	if got := c.Get(t.Context(), next, len(payload)); got != nil {
		t.Fatal("published a canceled write")
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("low space or cancellation left cache files: %v, %v", files, err)
	}
	c.Put(t.Context(), next, payload)
	if got := c.Get(t.Context(), next, len(payload)); !bytes.Equal(got, payload) {
		t.Fatal("cache could not resume after a skipped write")
	}
}

func TestCorruptEntryIsMissAndCanBeReplaced(t *testing.T) {
	dir, block := testCacheDir(t)
	c, err := Open(dir, 8*block, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	key := chunkKey("window")
	payload := []byte("Telegram content")
	c.Put(t.Context(), key, payload)
	file := filepath.Join(dir, hex.EncodeToString(key[:])+".chunk")
	f, err := os.OpenFile(file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0}, 0); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := c.Get(t.Context(), key, len(payload)); got != nil {
		t.Fatal("corruption of the same length was served")
	}
	c.Put(t.Context(), key, payload)
	if got := c.Get(t.Context(), key, len(payload)); !bytes.Equal(got, payload) {
		t.Fatalf("could not replace corrupt entry: %q", got)
	}
}

func testCacheDir(t *testing.T) (dir string, block int64) {
	t.Helper()
	parent := t.TempDir()
	var stat syscall.Statfs_t
	if err := syscall.Statfs(parent, &stat); err != nil {
		t.Fatal(err)
	}
	block = int64(stat.Frsize)
	if block == 0 {
		block = int64(stat.Bsize)
	}
	return filepath.Join(parent, "cache"), block
}

func TestTinyWindowsCountTowardDiskAllocationCap(t *testing.T) {
	dir, block := testCacheDir(t)
	c, err := Open(dir, 2*block, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Put(t.Context(), chunkKey("oldest"), []byte{1})
	c.Put(t.Context(), chunkKey("second"), []byte{2})
	c.Put(t.Context(), chunkKey("latest"), []byte{3})
	if got := c.Get(t.Context(), chunkKey("oldest"), 1); got != nil {
		t.Fatal("three tiny files occupy three blocks under a two-block cap")
	}
	if got := c.Get(t.Context(), chunkKey("latest"), 1); !bytes.Equal(got, []byte{3}) {
		t.Fatalf("newest entry was not cached: %v", got)
	}
}

func BenchmarkCacheConcurrent(b *testing.B) {
	c, err := Open(filepath.Join(b.TempDir(), "cache"), 8<<20, 0)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	data := make([]byte, maxWindow)
	var keys [4][32]byte
	for i := range keys {
		keys[i] = chunkKey(fmt.Sprint(i))
		c.Put(b.Context(), keys[i], data)
	}
	b.SetBytes(maxWindow)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if len(c.Get(b.Context(), keys[i%len(keys)], maxWindow)) != maxWindow {
				b.Error("cache miss")
				return
			}
			i++
		}
	})
}

func TestRestartReclaimsConcurrentPartials(t *testing.T) {
	dir, block := testCacheDir(t)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".partial-1", ".partial-202"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("aborted"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := Open(dir, block, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}
