// Package chunkcache stores complete, immutable download windows on disk.
package chunkcache

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
)

const (
	maxWindow = 1 << 20
	// Bound index memory even when the configured byte cap is large.
	maxEntries  = 65536
	partialName = ".partial"
	chunkSuffix = ".chunk"
)

type entry struct {
	name string
	size int64
}

// Cache owns a private directory. Disk operations are serialized so the cap
// and free-space check account for the pending write as well as committed
// entries. Fetches happen outside the cache.
type Cache struct {
	mu        sync.Mutex
	root      *os.Root
	dir       *os.File
	blockSize uint64
	maxBlocks uint64
	minFree   int64
	used      uint64
	order     list.List
	entries   map[string]*list.Element
	failed    bool
}

// Open takes exclusive ownership, removes interrupted writes and accounts
// for existing entries before allowing any reads or fills.
func Open(path string, maxBytes, minFreeBytes int64) (*Cache, error) {
	if maxBytes <= 0 || minFreeBytes < 0 {
		return nil, errors.New("invalid download cache limits")
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, errors.New("download cache must be a private directory (mode 0700)")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	c := &Cache{root: root, dir: dir, minFree: minFreeBytes, entries: make(map[string]*list.Element)}
	if err := c.restore(maxBytes); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Cache) restore(maxBytes int64) error {
	if err := lockDirectory(c.dir); err != nil {
		return fmt.Errorf("lock download cache: %w", err)
	}
	_, blockSize, err := diskSpace(c.dir)
	if err != nil {
		return err
	}
	c.blockSize = blockSize
	c.maxBlocks = uint64(maxBytes) / blockSize
	if err := c.root.Remove(partialName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for {
		files, err := c.dir.ReadDir(256)
		for _, file := range files {
			name := file.Name()
			if !isChunkName(name) {
				continue
			}
			info, err := file.Info()
			if err != nil {
				return err
			}
			size := info.Size()
			if info.IsDir() {
				return errors.New("unexpected directory in download cache")
			}
			if !info.Mode().IsRegular() || size <= sha256.Size || size > maxWindow+sha256.Size ||
				c.blocksFor(size) > c.maxBlocks {
				if err := c.root.Remove(name); err != nil {
					return err
				}
				continue
			}
			// Make room before accounting for this entry to avoid integer
			// overflow and keep the in-memory index bounded during startup.
			for c.blocksFor(size) > c.maxBlocks-c.used || len(c.entries) >= maxEntries {
				if !c.remove(c.order.Back()) {
					return errors.New("unable to trim download cache")
				}
			}
			c.add(name, size)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	for {
		enough, err := c.spaceAvailable(0)
		if err != nil {
			return err
		}
		if enough || c.order.Len() == 0 {
			return nil
		}
		if !c.remove(c.order.Back()) {
			return errors.New("unable to trim download cache")
		}
	}
}

// Round every cache file up to a filesystem block, including tiny tails.
func (c *Cache) blocksFor(size int64) uint64 {
	if size == 0 {
		return 0
	}
	return (uint64(size)-1)/c.blockSize + 1
}

func (c *Cache) spaceAvailable(pendingBlocks uint64) (bool, error) {
	available, _, err := diskSpace(c.dir)
	floor := c.blocksFor(c.minFree)
	return available >= floor && available-floor >= pendingBlocks, err
}

func isChunkName(name string) bool {
	hash, ok := strings.CutSuffix(name, chunkSuffix)
	if !ok || len(hash) != 2*sha256.Size {
		return false
	}
	var decoded [sha256.Size]byte
	_, err := hex.Decode(decoded[:], []byte(hash))
	return err == nil && nameFor(decoded) == name
}

func nameFor(key [sha256.Size]byte) string {
	return hex.EncodeToString(key[:]) + chunkSuffix
}

func checksum(key [sha256.Size]byte, data []byte) []byte {
	h := sha256.New()
	_, _ = h.Write(key[:])
	_, _ = h.Write(data)
	return h.Sum(nil)
}

// Get returns a verified window or nil. The size comes from the caller's
// stored document metadata, so a malformed cache file cannot grow the buffer.
func (c *Cache) Get(ctx context.Context, key [sha256.Size]byte, size int) []byte {
	if c == nil || size <= 0 || size > maxWindow || ctx.Err() != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed || c.root == nil || ctx.Err() != nil {
		return nil
	}
	name := nameFor(key)
	element := c.entries[name]
	if element == nil {
		return nil
	}
	if element.Value.(entry).size != int64(size+sha256.Size) {
		c.remove(element)
		return nil
	}
	data, err := c.read(name, size+sha256.Size)
	if err != nil || !bytes.Equal(checksum(key, data[:size]), data[size:]) {
		c.remove(element)
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	c.order.MoveToFront(element)
	return data[:size:size]
}

func (c *Cache) read(name string, size int) ([]byte, error) {
	f, err := c.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(size) {
		return nil, errors.New("invalid cached window")
	}
	data := make([]byte, size)
	_, err = io.ReadFull(f, data)
	return data, err
}

// Put is best-effort. It publishes a complete file with a single rename and
// never holds an additional copy of the supplied window.
func (c *Cache) Put(ctx context.Context, key [sha256.Size]byte, data []byte) {
	if c == nil || len(data) == 0 || len(data) > maxWindow || ctx.Err() != nil {
		return
	}
	size := int64(len(data) + sha256.Size)
	blocks := c.blocksFor(size)
	if blocks > c.maxBlocks {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	name := nameFor(key)
	if c.failed || c.root == nil || c.entries[name] != nil || ctx.Err() != nil {
		return
	}
	for {
		// Leave room for a directory block as well as the window file.
		enough, err := c.spaceAvailable(blocks + 1)
		if err != nil || ctx.Err() != nil {
			return
		}
		if enough && blocks <= c.maxBlocks-c.used && len(c.entries) < maxEntries {
			break
		}
		if c.order.Len() == 0 || !c.remove(c.order.Back()) {
			return
		}
	}

	f, err := c.root.OpenFile(partialName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	defer func() {
		if err := c.root.Remove(partialName); err != nil && !errors.Is(err, fs.ErrNotExist) {
			// The partial still consumes reserved space. Stop admitting new
			// entries until startup can reclaim it.
			c.failed = true
		}
	}()
	_, err = f.Write(data)
	if err == nil && ctx.Err() == nil {
		_, err = f.Write(checksum(key, data))
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || ctx.Err() != nil {
		return
	}
	enough, err := c.spaceAvailable(1)
	if err != nil || !enough || ctx.Err() != nil {
		return
	}
	if err := c.root.Rename(partialName, name); err == nil {
		c.add(name, size)
	}
}

func (c *Cache) add(name string, size int64) {
	c.entries[name] = c.order.PushFront(entry{name, size})
	c.used += c.blocksFor(size)
}

func (c *Cache) remove(element *list.Element) bool {
	e := element.Value.(entry)
	if err := c.root.Remove(e.name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.failed = true
		return false
	}
	delete(c.entries, e.name)
	c.order.Remove(element)
	c.used -= c.blocksFor(e.size)
	return true
}

func (c *Cache) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.root == nil {
		return nil
	}
	err := errors.Join(c.root.Close(), c.dir.Close())
	c.root = nil
	c.dir = nil
	return err
}
