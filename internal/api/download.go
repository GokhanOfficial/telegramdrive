package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/chunkcache"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

type downloadPart struct {
	offset, size, stored int64
	channelID            int64
	hash                 string
	ref                  tg.MessageRef
	account              *int64
	readers              []tg.AccountID
}

type downloadReader struct {
	ctx         context.Context
	storage     tg.Storage
	diskCache   *chunkcache.Cache
	owner       int64
	uid         string
	headerHash  [sha256.Size]byte
	parts       []downloadPart
	size        int64
	offset      int64
	decrypt     *tgcrypto.Decryptor
	cachePart   int
	cacheOffset int64
	cache       []byte
	prefetch    int
	ahead       map[windowKey]chan readResult
}

func (f *downloadReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.offset
	case io.SeekEnd:
		offset += f.size
	default:
		return f.offset, errors.New("invalid seek origin")
	}
	if offset < 0 || offset > f.size {
		return f.offset, errors.New("seek outside file")
	}
	f.offset = offset
	return offset, nil
}

func (f *downloadReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if f.offset >= f.size {
		return 0, io.EOF
	}
	index := sort.Search(len(f.parts), func(i int) bool {
		return f.parts[i].offset+f.parts[i].size > f.offset
	})
	if index >= len(f.parts) || f.parts[index].offset > f.offset {
		return 0, io.ErrUnexpectedEOF
	}
	part := f.parts[index]
	offset := f.offset - part.offset
	length := min(int64(len(p)), part.size-offset, int64(tg.MaxReadLimit))
	storedOffset, storedLength := offset, length
	if f.decrypt != nil {
		partStart := part.offset / tgcrypto.BlockSize * (tgcrypto.BlockSize + tgcrypto.TagSize)
		if index != 0 {
			partStart += tgcrypto.HeaderSize
		}
		storedOffset, storedLength = f.decrypt.StoredRange(f.offset, length)
		storedOffset -= partStart
		storedLength = min(storedLength, part.stored-storedOffset)
	}
	if storedOffset < 0 || storedLength <= 0 || storedLength > part.stored-storedOffset {
		return 0, io.ErrUnexpectedEOF
	}
	raw, err := f.readStored(index, storedOffset, storedLength)
	if err != nil {
		return 0, err
	}
	if f.decrypt != nil {
		raw, err = f.decrypt.OpenBlocks(raw, f.offset/tgcrypto.BlockSize, f.offset, length, f.size)
		if err != nil {
			return 0, err
		}
	}
	n := copy(p, raw)
	f.offset += int64(n)
	return n, nil
}

func (f *downloadReader) readStored(index int, offset, length int64) ([]byte, error) {
	part := f.parts[index]
	if len(part.readers) == 0 {
		return nil, tg.ErrForbidden
	}
	out := make([]byte, 0, length)
	for int64(len(out)) < length {
		window := offset / tg.MaxReadLimit * tg.MaxReadLimit
		if f.cachePart != index || f.cacheOffset != window || f.cache == nil {
			data, err := f.window(index, window)
			if err != nil {
				return nil, err
			}
			f.cachePart, f.cacheOffset, f.cache = index, window, data
			f.prefetchWindows(index, window)
		}
		start := offset - window
		if start >= int64(len(f.cache)) {
			return nil, io.ErrUnexpectedEOF
		}
		count := min(length-int64(len(out)), int64(len(f.cache))-start)
		out = append(out, f.cache[start:start+count]...)
		offset += count
	}
	return out, nil
}

type windowKey struct {
	part   int
	offset int64
}
type readResult struct {
	bytes []byte
	err   error
}

func (f *downloadReader) fetchWindow(index int, offset int64) ([]byte, error) {
	p := f.parts[index]
	if err := f.ctx.Err(); err != nil {
		return nil, err
	}
	if len(p.readers) == 0 {
		return nil, tg.ErrForbidden
	}
	var key [sha256.Size]byte
	size := min(p.stored-offset, tg.MaxReadLimit)
	if f.diskCache != nil {
		// Scope immutable stored bytes by owner, file, Telegram document
		// and representation. Names, paths and caption revisions can change.
		key = sha256.Sum256(fmt.Appendf(nil, "download-v1/%d/%q/%x/%d/%d/%q/%d/%d/%d/%d",
			f.owner, f.uid, f.headerHash, p.ref.Channel, p.ref.MessageID, p.hash, p.offset, p.size, p.stored, offset))
		if data := f.diskCache.Get(f.ctx, key, int(size)); data != nil {
			return data, nil
		}
	}
	var data []byte
	var err error
	for _, id := range p.readers {
		data, err = f.storage.ReadRange(f.ctx, id, p.ref, offset, tg.MaxReadLimit)
		if err == nil || f.ctx.Err() != nil {
			break
		}
	}
	if err == nil && int64(len(data)) == size {
		f.diskCache.Put(f.ctx, key, data)
	}
	return data, err
}

func (f *downloadReader) window(index int, offset int64) ([]byte, error) {
	key := windowKey{index, offset}
	if pending := f.ahead[key]; pending != nil {
		delete(f.ahead, key)
		select {
		case <-f.ctx.Done():
			return nil, f.ctx.Err()
		case result := <-pending:
			return result.bytes, result.err
		}
	}
	return f.fetchWindow(index, offset)
}

func (f *downloadReader) prefetchWindows(index int, offset int64) {
	if f.prefetch == 0 {
		return
	}
	for key := range f.ahead {
		if key.part != index || key.offset <= offset {
			delete(f.ahead, key)
		}
	}
	for n := 1; n <= f.prefetch; n++ {
		next := offset + int64(n)*tg.MaxReadLimit
		if next >= f.parts[index].stored {
			break
		}
		key := windowKey{index, next}
		if f.ahead[key] != nil {
			continue
		}
		result := make(chan readResult, 1)
		f.ahead[key] = result
		go func() {
			data, err := f.fetchWindow(index, next)
			result <- readResult{data, err}
		}()
	}
}

func (s *server) enablePrefetch(ctx context.Context, r *downloadReader) error {
	settings, err := s.settings(ctx)
	if err != nil {
		return err
	}
	r.prefetch = int(settingValue(settings, "download-prefetch", int64(2)))
	if r.prefetch > 0 {
		r.ahead = make(map[windowKey]chan readResult, r.prefetch)
	}
	return nil
}

// prefetchDownloadRange is a read-ahead heuristic. ServeContent validates
// the request and selects which byte ranges to serve.
func prefetchDownloadRange(header string, size int64) bool {
	if header == "" {
		return true
	}
	ranges, ok := strings.CutPrefix(header, "bytes=")
	if !ok {
		return false
	}
	for r := range strings.SplitSeq(ranges, ",") {
		first, last, ok := strings.Cut(r, "-")
		if !ok {
			continue
		}
		first, last = strings.TrimSpace(first), strings.TrimSpace(last)
		if first == "" {
			length, err := strconv.ParseInt(last, 10, 64)
			if err == nil && min(length, size) > tg.MaxReadLimit {
				return true
			}
			continue
		}
		start, err := strconv.ParseInt(first, 10, 64)
		if err != nil || start < 0 || start >= size {
			continue
		}
		if last == "" {
			return true
		}
		end, err := strconv.ParseInt(last, 10, 64)
		if err == nil && end >= start && min(end, size-1)-start >= tg.MaxReadLimit {
			return true
		}
	}
	return false
}

func (s *server) downloadParts(ctx context.Context, id int64) ([]downloadPart, error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT p.plain_offset, p.plain_size, p.stored_size,
		p.channel_id, c.telegram_id, p.message_id, a.id, p.part_hash, COALESCE(c.owner_user_id = n.user_id, FALSE)
		FROM file_parts p JOIN nodes n ON n.id = p.node_id JOIN channels c ON c.id = p.channel_id
		LEFT JOIN accounts a ON a.id = p.account_id AND a.owner_user_id = c.owner_user_id
		WHERE p.node_id = ? ORDER BY p.part_no`), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []downloadPart
	for rows.Next() {
		var p downloadPart
		var owned bool
		if err := rows.Scan(&p.offset, &p.size, &p.stored, &p.channelID, &p.ref.Channel, &p.ref.MessageID, &p.account, &p.hash, &owned); err != nil {
			return nil, err
		}
		if !owned {
			return nil, tg.ErrForbidden
		}
		parts = append(parts, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	for i := range parts {
		p := &parts[i]
		p.readers, err = s.channelReaders(ctx, p.channelID, p.account)
		if err != nil {
			return nil, err
		}
	}
	return parts, nil
}

func (s *server) channelReaders(ctx context.Context, channelID int64, fallback *int64) ([]tg.AccountID, error) {
	return s.channelAccounts(ctx, channelID, fallback, false)
}

func (s *server) channelAccounts(ctx context.Context, channelID int64, fallback *int64, botsOnly bool) ([]tg.AccountID, error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT a.id FROM accounts a
		JOIN account_channels ac ON ac.account_id = a.id
		JOIN channels c ON c.id = ac.channel_id AND c.owner_user_id = a.owner_user_id
		WHERE c.id = ? AND ac.is_admin = TRUE AND a.enabled = TRUE
		AND (a.kind = 'bot' OR (? = FALSE AND a.is_premium = TRUE))
		AND (a.paused_until IS NULL OR a.paused_until <= ?)
		ORDER BY CASE WHEN a.kind = 'bot' THEN 0 WHEN a.id = ? THEN 1 ELSE 2 END, a.id`), channelID, botsOnly, time.Now().UTC(), fallback)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []tg.AccountID
	for rows.Next() {
		var id tg.AccountID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *server) openDownload(ctx context.Context, owner, id int64) (node, *downloadReader, error) {
	n, err := s.activeNode(ctx, s.db, owner, id)
	if err != nil {
		return n, nil, err
	}
	if n.Kind != "file" {
		return n, nil, sql.ErrNoRows
	}
	parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
	if _, _, err := s.ancestors(ctx, s.db, owner, parent); err != nil {
		return n, nil, err
	}
	reader := &downloadReader{ctx: ctx, storage: s.storage, size: n.Size,
		diskCache: s.downloadCache, owner: owner, uid: n.UID}
	if n.Size == 0 {
		return n, reader, nil
	}
	reader.parts, err = s.downloadParts(ctx, id)
	if err != nil {
		return n, nil, err
	}
	var end int64
	for _, p := range reader.parts {
		if p.offset != end || p.size <= 0 || len(p.readers) == 0 {
			return n, nil, io.ErrUnexpectedEOF
		}
		end += p.size
	}
	if end != n.Size {
		return n, nil, io.ErrUnexpectedEOF
	}
	if n.Encrypted {
		key, err := s.masterKey()
		if err != nil {
			return n, nil, err
		}
		var header []byte
		if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT enc_header FROM nodes WHERE id = ?"), id).Scan(&header); err != nil {
			return n, nil, err
		}
		reader.headerHash = sha256.Sum256(header)
		reader.decrypt, err = tgcrypto.NewDecryptor(key, header)
		if err != nil {
			return n, nil, err
		}
	}
	return n, reader, nil
}

const plainTextDownloadType = "text/plain; charset=utf-8"

// Distroless images do not have a system MIME database.
var downloadMediaTypes = map[string]string{
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".webm": "video/webm",
	".mov":  "video/quicktime",
	".ogv":  "video/ogg",
	".mkv":  "video/x-matroska",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".ico":  "image/x-icon",
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".aac":  "audio/aac",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".wav":  "audio/wav",
	".flac": "audio/flac",
	".opus": "audio/opus",
	".vtt":  "text/vtt; charset=utf-8",
	".srt":  plainTextDownloadType,
	".svg":  "image/svg+xml",

	".pdf":      "application/pdf",
	".md":       "text/markdown; charset=utf-8",
	".markdown": "text/markdown; charset=utf-8",
	".json":     "application/json; charset=utf-8",
	".csv":      "text/csv; charset=utf-8",
	".tsv":      "text/tab-separated-values; charset=utf-8",

	".txt":  plainTextDownloadType,
	".log":  plainTextDownloadType,
	".ini":  plainTextDownloadType,
	".toml": plainTextDownloadType,
	".conf": plainTextDownloadType,
	".cfg":  plainTextDownloadType,
	".yaml": plainTextDownloadType,
	".yml":  plainTextDownloadType,
	".nfo":  plainTextDownloadType,
	".sql":  plainTextDownloadType,
	".sh":   plainTextDownloadType,
	".bash": plainTextDownloadType,
	".py":   plainTextDownloadType,
	".go":   plainTextDownloadType,
	".ts":   plainTextDownloadType,
	".tsx":  plainTextDownloadType,
	".js":   plainTextDownloadType,
	".jsx":  plainTextDownloadType,
	".css":  plainTextDownloadType,
	".rs":   plainTextDownloadType,
	".c":    plainTextDownloadType,
	".h":    plainTextDownloadType,
	".cpp":  plainTextDownloadType,
	".java": plainTextDownloadType,
	".kt":   plainTextDownloadType,
}

func downloadContentType(n node) string {
	const binary = "application/octet-stream"
	stored, _, err := mime.ParseMediaType(n.MIME)
	if n.MIME == "" || stored == binary {
		if inferred := downloadMediaTypes[strings.ToLower(path.Ext(n.Name))]; inferred != "" {
			return inferred
		}
	}
	if err == nil {
		return stored
	}
	return binary
}

func inlineDownloadAllowed(contentType string) bool {
	base, _, _ := mime.ParseMediaType(contentType)
	switch base {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/bmp",
		"video/mp4", "video/webm", "video/quicktime", "video/ogg", "video/x-matroska",
		"audio/mpeg", "audio/mp4", "audio/aac", "audio/ogg", "audio/wav", "audio/flac", "audio/opus",
		"application/pdf", "application/json",
		"text/plain", "text/markdown", "text/csv", "text/tab-separated-values", "text/vtt":
		return true
	default:
		return false
	}
}

func downloadDisposition(name, contentType string, inline bool) string {
	disposition := "attachment"
	if inline && inlineDownloadAllowed(contentType) {
		switch strings.ToLower(path.Ext(name)) {
		case ".html", ".htm", ".svg", ".js", ".xml":
			// These formats remain attachments even if served as plain text.
		case ".srt":
			// Preserve the existing disposition for SubRip served as plain text.
			if contentType != plainTextDownloadType && contentType != "text/plain" {
				disposition = "inline"
			}
		default:
			disposition = "inline"
		}
	}
	return mime.FormatMediaType(disposition, map[string]string{"filename": name})
}

func (s *server) content(w http.ResponseWriter, r *http.Request, u user, _ string) {
	h := w.Header()
	h.Set("Content-Security-Policy", "sandbox")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid file ID")
		return
	}
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	n, reader, err := s.openDownload(ctx, owner, id)
	if errors.Is(err, errKeyLocked) {
		problem(w, http.StatusLocked, "key_locked", "The master key is locked")
		return
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	if r.Method == http.MethodGet && prefetchDownloadRange(r.Header.Get("Range"), n.Size) {
		if err := s.enablePrefetch(ctx, reader); err != nil {
			failed(w, r, err)
			return
		}
	}
	contentType := downloadContentType(n)
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", downloadDisposition(n.Name, contentType, r.URL.Query().Get("inline") == "1"))
	h.Set("ETag", fmt.Sprintf("\"%s-%d-%d\"", n.UID, n.Size, n.Modified.UnixNano()))
	h.Set("X-Accel-Buffering", "no")
	if n.Encrypted {
		h.Set("Cache-Control", "no-store")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
	h.Add("Vary", "Cookie")
	s.serveFileContent(w, r, owner, n, reader)
}
