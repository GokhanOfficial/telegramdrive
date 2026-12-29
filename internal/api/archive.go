package api

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	arc "github.com/GokhanOfficial/telegramdrive/internal/archive"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const (
	maxArchiveEntries    = 10_000
	maxArchiveDirBytes   = 16 << 20
	maxArchiveInlineSize = 25 << 20
	// maxArchiveEntryRatio is checked once an entry has unpacked to more than
	// 1 MiB, like the ratio limit of archive jobs.
	maxArchiveEntryRatio = 200
)

// archiveInspectWait is how long a ZIP preview waits while another request
// parses an archive.
var archiveInspectWait = 10 * time.Second

// Seek and Read must be atomic with respect to other ReadAt calls. Leave
// download prefetch disabled: ZIP directory and entry reads are nonsequential.
type archiveReaderAt struct {
	mu     sync.Mutex
	reader *downloadReader
	budget int64 // bytes that may still be read, or noReadBudget
}

// noReadBudget lifts the limit on reads that holds while the central directory
// is parsed. Zero is a budget that is used up.
const noReadBudget = -1

func (a *archiveReaderAt) ReadAt(p []byte, off int64) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.budget >= 0 {
		if int64(len(p)) > a.budget {
			return 0, zip.ErrFormat
		}
		a.budget -= int64(len(p))
	}
	if _, err := a.reader.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(a.reader, p)
}

// Meter Telegram windows, including TGDE overhead, but exclude cache hits.
type archiveStorage struct {
	tg.Storage
	bytes atomic.Int64
}

func (m *archiveStorage) ReadRange(ctx context.Context, account tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	data, err := m.Storage.ReadRange(ctx, account, ref, offset, limit)
	m.bytes.Add(int64(len(data)))
	return data, err
}

func archiveProblem(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, zip.ErrFormat), errors.Is(err, zip.ErrAlgorithm), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		problem(w, http.StatusUnprocessableEntity, "invalid_archive", "File is not a readable ZIP archive")
	default:
		archiveStorageUnavailable(w)
	}
}

func archiveStorageUnavailable(w http.ResponseWriter) {
	problem(w, http.StatusServiceUnavailable, "storage_unavailable", "Unable to read archive from storage")
}

func (s *server) withArchive(serve func(w http.ResponseWriter, r *http.Request, zr *zip.Reader, size int64)) sessionHandler {
	return func(w http.ResponseWriter, r *http.Request, u user, _ string) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			problem(w, http.StatusBadRequest, "invalid_id", "Invalid file ID")
			return
		}
		owner, _ := strconv.ParseInt(u.ID, 10, 64)
		ctx, stop := context.WithCancelCause(r.Context())
		defer stop(nil)
		n, reader, err := s.openDownload(ctx, owner, id)
		switch {
		case n.Kind == "dir":
			problem(w, http.StatusBadRequest, "invalid_request", "Expected a file")
			return
		case errors.Is(err, errKeyLocked):
			problem(w, http.StatusLocked, "key_locked", "The master key is locked")
			return
		case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, tg.ErrForbidden):
			archiveStorageUnavailable(w)
			return
		case err != nil:
			failed(w, r, err)
			return
		case n.Size == 0:
			archiveProblem(w, zip.ErrFormat)
			return
		}
		defer reader.Close()
		meter := &archiveStorage{Storage: reader.storage}
		reader.storage = meter
		defer func() { s.recordBandwidth(r.Context(), owner, 0, meter.bytes.Load()) }()
		ra := &archiveReaderAt{reader: reader, budget: maxArchiveDirBytes}
		zr, err := s.readZIPDirectory(ctx, stop, ra, n.Size)
		if errors.As(err, new(*arc.Error)) {
			if errors.Is(err, arc.Busy) {
				w.Header().Set("Retry-After", "2")
			}
			archiveFailure(w, err)
			return
		}
		// Clear directory-parse budget before streaming entry payloads.
		ra.mu.Lock()
		ra.budget = noReadBudget
		ra.mu.Unlock()
		// No entry is ever written to disk. Normalize even non-local names for display.
		if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
			archiveProblem(w, err)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		serve(w, r, zr, n.Size)
	}
}

// readZIPDirectory parses a central directory, which takes several times its
// size in memory, for one request at a time. stop cancels ctx if it takes more
// than the server can spare.
func (s *server) readZIPDirectory(ctx context.Context, stop context.CancelCauseFunc, ra io.ReaderAt, size int64) (*zip.Reader, error) {
	timer := time.NewTimer(archiveInspectWait)
	defer timer.Stop()
	select {
	case s.inspectSlot <- struct{}{}:
		defer func() { <-s.inspectSlot }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, arc.Busy
	}
	watched, done := context.WithCancel(ctx)
	defer done()
	watchArchiveMemory(watched, stop, s.archives.limits.MaxMemoryBytes)
	zr, err := zip.NewReader(ra, size)
	if errors.Is(context.Cause(ctx), arc.Memory) {
		return nil, arc.Memory
	}
	return zr, err
}

// entryGuard stops an entry that unpacks to more than its header or the
// preview limit allows. Headers are written by whoever made the archive.
type entryGuard struct {
	io.Reader
	n, limit, packed uint64
}

func (g *entryGuard) Read(p []byte) (int, error) {
	n, err := g.Reader.Read(p)
	g.n += uint64(n)
	if g.n > g.limit || suspiciousRatio(g.n, g.packed) {
		return 0, zip.ErrFormat
	}
	return n, err
}

func suspiciousRatio(size, packed uint64) bool {
	return size > 1<<20 && (size-1)/maxArchiveEntryRatio >= packed
}

type archiveEntry struct {
	Index          int       `json:"index"`
	Path           string    `json:"path"`
	Name           string    `json:"name"`
	Dir            bool      `json:"dir"`
	Size           uint64    `json:"size"`
	CompressedSize uint64    `json:"compressed_size"`
	ModifiedAt     time.Time `json:"modified_at"`
	Method         string    `json:"method"`
	Encrypted      bool      `json:"encrypted"`
}

func archivePath(name string) string {
	return strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(name, `\`, "/")), "/")
}

func archiveDir(f *zip.File) bool {
	return f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") || strings.HasSuffix(f.Name, `\`)
}

func archiveMethod(method uint16) string {
	switch method {
	case zip.Store:
		return "store"
	case zip.Deflate:
		return "deflate"
	default:
		return fmt.Sprintf("method_%d", method)
	}
}

func listArchive(w http.ResponseWriter, _ *http.Request, zr *zip.Reader, _ int64) {
	entries := make([]archiveEntry, 0, min(len(zr.File), maxArchiveEntries))
	var compressed, uncompressed uint64
	for i, f := range zr.File {
		compressed += f.CompressedSize64
		uncompressed += f.UncompressedSize64
		if i >= maxArchiveEntries {
			continue
		}
		p := archivePath(f.Name)
		entries = append(entries, archiveEntry{
			Index: i, Path: p, Name: path.Base(p), Dir: archiveDir(f),
			Size: f.UncompressedSize64, CompressedSize: f.CompressedSize64,
			ModifiedAt: f.Modified.UTC(), Method: archiveMethod(f.Method), Encrypted: f.Flags&1 != 0,
		})
	}
	respond(w, http.StatusOK, map[string]any{
		"format": "zip", "total_entries": len(zr.File), "truncated": len(zr.File) > maxArchiveEntries,
		"total_uncompressed": uncompressed, "total_compressed": compressed, "entries": entries,
	})
}

// serveArchiveEntry sends one entry of an archive of size bytes.
func serveArchiveEntry(w http.ResponseWriter, r *http.Request, zr *zip.Reader, size int64) {
	q := r.URL.Query()
	var f *zip.File
	switch {
	case q.Has("index"):
		index, err := strconv.Atoi(q.Get("index"))
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			problem(w, http.StatusBadRequest, "invalid_query", "Invalid ZIP entry index")
			return
		}
		if err == nil && index >= 0 && index < len(zr.File) {
			f = zr.File[index]
		}
	case q.Get("path") != "":
		for _, candidate := range zr.File {
			if archivePath(candidate.Name) == q.Get("path") {
				f = candidate
				break
			}
		}
	default:
		problem(w, http.StatusBadRequest, "invalid_query", "Provide an entry index or path")
		return
	}
	switch {
	case f == nil:
		problem(w, http.StatusNotFound, "not_found", "ZIP entry not found")
		return
	case archiveDir(f):
		problem(w, http.StatusBadRequest, "invalid_request", "Cannot download a directory")
		return
	case f.Flags&1 != 0:
		problem(w, http.StatusUnprocessableEntity, "encrypted_archive_entry", "Encrypted ZIP entries are not supported")
		return
	case q.Get("inline") == "1" && f.UncompressedSize64 > maxArchiveInlineSize:
		problem(w, http.StatusRequestEntityTooLarge, "payload_too_large", "ZIP entry exceeds the inline preview limit")
		return
	}
	// The ratio limits trust the packed size, so the archive has to have room
	// for it. The offset itself comes from the entry and can lie outside too.
	off, err := f.DataOffset()
	switch {
	case err != nil:
		archiveProblem(w, err)
		return
	case off < 0 || off > size || f.CompressedSize64 > uint64(size-off):
		archiveProblem(w, zip.ErrFormat)
		return
	case suspiciousRatio(f.UncompressedSize64, f.CompressedSize64):
		archiveFailure(w, arc.Ratio) // it would be cut off below
		return
	}
	limit := f.UncompressedSize64
	if q.Get("inline") == "1" {
		limit = min(limit, maxArchiveInlineSize)
	}
	rc, err := f.Open()
	if err != nil {
		archiveProblem(w, err)
		return
	}
	defer rc.Close()
	name := strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || c == ':' {
			return '_'
		}
		return c
	}, path.Base(archivePath(f.Name)))
	if name == "." || name == ".." || name == "" {
		name = "download"
	}
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = downloadContentType(node{Name: name})
	}
	h := w.Header()
	h.Set("Accept-Ranges", "none")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", downloadDisposition(name, contentType, q.Get("inline") == "1"))
	if f.UncompressedSize64 <= math.MaxInt64 {
		h.Set("Content-Length", strconv.FormatUint(f.UncompressedSize64, 10))
	}
	h.Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		return
	}
	// Read through EOF so archive/zip verifies the declared size and CRC.
	if _, err := io.Copy(w, &entryGuard{Reader: rc, limit: limit, packed: f.CompressedSize64}); err != nil {
		panic(http.ErrAbortHandler)
	}
}
