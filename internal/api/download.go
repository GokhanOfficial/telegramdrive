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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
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
	readers              []tg.AccountID // in order of preference, see channelReaders
	bots                 int            // length of the leading run of bots in readers
}

// readsPerAccount is how many Telegram reads of an account run at once. More
// draw flood waits (docs/telegram-limits.md).
const readsPerAccount = tg.MaxConcurrentReads

// readerRetry is how long a download prefers its other readers over one whose
// read failed.
const readerRetry = 30 * time.Second

// readBalancer spreads concurrent downloads over a channel's bots. The zero
// value is ready to use. A nil balancer always takes the first reader.
type readBalancer struct {
	mu     sync.Mutex
	active map[tg.AccountID]int
	// flooded holds the end of each account's FLOOD_WAIT on reads. An account
	// paused by a post may still read, so accounts.paused_until does not tell.
	flooded map[tg.AccountID]time.Time
}

func (b *readBalancer) flood(id tg.AccountID, until time.Time) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.flooded == nil {
		b.flooded = make(map[tg.AccountID]time.Time)
	}
	if until.After(b.flooded[id]) {
		b.flooded[id] = until
	}
}

// floodEnd reports when id may read again, or the zero time if it may now.
func (b *readBalancer) floodEnd(id tg.AccountID) time.Time {
	if b == nil {
		return time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	until := b.flooded[id]
	if !until.After(time.Now()) {
		delete(b.flooded, id)
		return time.Time{}
	}
	return until
}

// allFlooded reports when the first of readers may read again, or the zero
// time if one of them may now.
func (b *readBalancer) allFlooded(readers []tg.AccountID) time.Time {
	var first time.Time
	for _, id := range readers {
		until := b.floodEnd(id)
		if until.IsZero() {
			return until
		}
		if first.IsZero() || until.Before(first) {
			first = until
		}
	}
	return first
}

// take picks the first bot with a free read and counts the read until
// release. Further bots, which may have to connect first, are used only while
// the earlier ones are busy; when all are, the one with the fewest reads. With
// no bots the first reader is used: user sessions never share the load.
func (b *readBalancer) take(readers []tg.AccountID, bots int) int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	best := 0
	for i, id := range readers[:bots] {
		if b.active[id] < readsPerAccount {
			best = i
			break
		}
		if b.active[id] < b.active[readers[best]] {
			best = i
		}
	}
	if b.active == nil {
		b.active = make(map[tg.AccountID]int)
	}
	b.active[readers[best]]++
	return best
}

func (b *readBalancer) release(id tg.AccountID) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active[id]--; b.active[id] == 0 {
		delete(b.active, id)
	}
}

type downloadReader struct {
	// ServeContent may still be reading a multipart response on another
	// goroutine when the client disconnects and the handler calls Close.
	mu          sync.Mutex
	closed      bool
	ctx         context.Context
	storage     tg.Storage
	router      *accounts.Router
	reads       *readBalancer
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
	ahead       map[windowKey]*pendingWindow
	workers     sync.WaitGroup
	scratch     tgcrypto.BlockBuffer
	blockStart  int64
	plain       []byte
	split       []byte
	// skipUntil holds the readers that failed recently. Prefetches share it.
	skipMu    sync.Mutex
	skipUntil map[tg.AccountID]time.Time
}

func (f *downloadReader) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return f.offset, io.ErrClosedPipe
	}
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
	if offset != f.offset {
		f.cancelAhead()
	}
	f.offset = offset
	return offset, nil
}

func (f *downloadReader) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.offset >= f.size {
		return 0, io.EOF
	}
	start := f.offset
	limit := min(int64(len(p)), f.size-start, int64(tg.MaxReadLimit))
	var n int
	for int64(n) < limit {
		data, err := f.chunk(limit - int64(n))
		if err != nil {
			// A later block failed authentication. Never expose a partial range.
			clear(p[:n])
			f.offset = start
			return 0, err
		}
		n += copy(p[n:], data)
		f.offset += int64(len(data))
	}
	return n, nil
}

// WriteTo passes verified blocks or cached Telegram windows directly to the
// destination. Always go through its Write method (including bandwidth meters).
func (f *downloadReader) WriteTo(w io.Writer) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, io.ErrClosedPipe
	}
	start := f.offset
	for f.offset < f.size {
		data, err := f.chunk(f.size - f.offset)
		if err != nil {
			return f.offset - start, err
		}
		n, err := w.Write(data)
		if n < 0 || n > len(data) {
			return f.offset - start, io.ErrShortWrite
		}
		f.offset += int64(n)
		if err != nil {
			return f.offset - start, err
		}
		if n != len(data) {
			return f.offset - start, io.ErrShortWrite
		}
	}
	return f.offset - start, nil
}

// chunk borrows bytes at the current position until the next read. The
// plaintext cache is keyed by absolute position, including after a seek.
func (f *downloadReader) chunk(limit int64) ([]byte, error) {
	if off := f.offset - f.blockStart; off >= 0 && off < int64(len(f.plain)) {
		return f.plain[off : off+min(limit, int64(len(f.plain))-off)], nil
	}
	index := sort.Search(len(f.parts), func(i int) bool {
		return f.parts[i].offset+f.parts[i].size > f.offset
	})
	if index >= len(f.parts) || f.parts[index].offset > f.offset {
		return nil, io.ErrUnexpectedEOF
	}
	part := f.parts[index]
	off := f.offset - part.offset
	limit = min(limit, part.size-off)
	if f.decrypt == nil {
		return f.readStored(index, off, min(limit, tg.MaxReadLimit-off%tg.MaxReadLimit))
	}
	const block = tgcrypto.BlockSize
	start := f.offset / block * block
	length := min(int64(block), f.size-start)
	if start < part.offset || start+length > part.offset+part.size {
		return nil, io.ErrUnexpectedEOF
	}
	stored := (start - part.offset) / block * (block + tgcrypto.TagSize)
	if index == 0 {
		stored += tgcrypto.HeaderSize
	}
	raw, err := f.readStored(index, stored, length+tgcrypto.TagSize)
	if err != nil {
		return nil, err
	}
	// Invalidate before opening: an authentication error clears the scratch.
	f.plain, err = f.decrypt.OpenBlocksInto(&f.scratch, raw, start/block, start, length, f.size)
	if err != nil {
		return nil, err
	}
	f.blockStart = start
	offset := f.offset - start
	return f.plain[offset : offset+min(limit, length-offset)], nil
}

func (f *downloadReader) readStored(index int, offset, length int64) ([]byte, error) {
	part := f.parts[index]
	if len(part.readers) == 0 {
		return nil, tg.ErrForbidden
	}
	if offset < 0 || length <= 0 || length > part.stored-offset {
		return nil, io.ErrUnexpectedEOF
	}
	var out []byte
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
		if count == length {
			return f.cache[start : start+count], nil
		}
		// Only a sealed block straddling a Telegram window needs assembly.
		if out == nil {
			if int64(cap(f.split)) < length {
				f.split = make([]byte, 0, tgcrypto.BlockSize+tgcrypto.TagSize)
			}
			out = f.split[:0]
		}
		out = append(out, f.cache[start:start+count]...)
		offset += count
	}
	return out, nil
}

type pendingWindow struct {
	cancel context.CancelFunc
	result chan readResult
}

func (f *downloadReader) cancelAhead() {
	for key, p := range f.ahead {
		p.cancel()
		delete(f.ahead, key)
	}
}

func (f *downloadReader) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	f.cancelAhead()
	f.workers.Wait()
	clear(f.plain)
	f.plain = nil
	f.scratch.Clear()
	return nil
}

type windowKey struct {
	part   int
	offset int64
}
type readResult struct {
	bytes []byte
	err   error
}

// usableReaders returns the readers of p worth calling now, and how many bots
// lead them. Readers that failed a moment ago come last: they are called again
// only if no other one works. An account in a FLOOD_WAIT is not called at all.
func (f *downloadReader) usableReaders(p downloadPart) ([]tg.AccountID, int) {
	var fresh, failed []tg.AccountID
	var bots, failedBots int
	now := time.Now()
	f.skipMu.Lock()
	defer f.skipMu.Unlock()
	for i, id := range p.readers {
		switch {
		case !f.reads.floodEnd(id).IsZero():
		case f.skipUntil[id].After(now):
			failed = append(failed, id)
			if i < p.bots {
				failedBots++
			}
		default:
			fresh = append(fresh, id)
			if i < p.bots {
				bots++
			}
		}
	}
	if len(fresh) == 0 {
		bots = failedBots
	}
	return append(fresh, failed...), bots
}

// readFailed makes the download avoid reader id for a while after err.
func (f *downloadReader) readFailed(ctx context.Context, id tg.AccountID, err error) {
	until := time.Now().Add(readerRetry)
	var flood tg.FloodWait
	flooded := errors.As(err, &flood)
	if flooded {
		until = time.Now().Add(flood.RetryDelay())
		f.reads.flood(id, until)
	}
	if f.router != nil && (flooded || errors.Is(err, tg.ErrAuthRevoked)) {
		_ = f.router.Report(context.WithoutCancel(ctx), int64(id), err)
	}
	f.skipMu.Lock()
	defer f.skipMu.Unlock()
	if f.skipUntil == nil {
		f.skipUntil = make(map[tg.AccountID]time.Time)
	}
	f.skipUntil[id] = until
}

func (f *downloadReader) fetchWindow(ctx context.Context, index int, offset int64) ([]byte, error) {
	p := f.parts[index]
	if err := ctx.Err(); err != nil {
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
		if data := f.diskCache.Get(ctx, key, int(size)); data != nil {
			return data, nil
		}
	}
	var data []byte
	var err error
	readers, bots := f.usableReaders(p)
	if len(readers) == 0 {
		return nil, accounts.ErrNoAccount{RetryAt: f.reads.allFlooded(p.readers)}
	}
	for len(readers) > 0 {
		i := f.reads.take(readers, bots)
		id := readers[i]
		data, err = f.storage.ReadRange(ctx, id, p.ref, offset, tg.MaxReadLimit)
		f.reads.release(id)
		// Message IDs are channel-wide: a document one reader does not find is
		// gone for all of them.
		if err == nil || ctx.Err() != nil || errors.Is(err, tg.ErrNotFound) {
			break
		}
		f.readFailed(ctx, id, err)
		readers = slices.Delete(readers, i, i+1)
		if i < bots {
			bots--
		}
	}
	if err == nil && int64(len(data)) == size {
		f.diskCache.Put(ctx, key, data)
	}
	return data, err
}

func (f *downloadReader) window(index int, offset int64) ([]byte, error) {
	key := windowKey{index, offset}
	if pending := f.ahead[key]; pending != nil {
		delete(f.ahead, key)
		defer pending.cancel()
		select {
		case <-f.ctx.Done():
			return nil, f.ctx.Err()
		case result := <-pending.result:
			return result.bytes, result.err
		}
	}
	return f.fetchWindow(f.ctx, index, offset)
}

func (f *downloadReader) prefetchWindows(index int, offset int64) {
	if f.prefetch == 0 {
		return
	}
	for key := range f.ahead {
		if key.part != index || key.offset <= offset || key.offset > offset+int64(f.prefetch)*tg.MaxReadLimit {
			f.ahead[key].cancel()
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
		ctx, cancel := context.WithCancel(f.ctx)
		pending := &pendingWindow{cancel: cancel, result: make(chan readResult, 1)}
		f.ahead[key] = pending
		f.workers.Go(func() {
			data, err := f.fetchWindow(ctx, index, next)
			pending.result <- readResult{data, err}
		})
	}
}

func (s *server) enablePrefetch(ctx context.Context, r *downloadReader) error {
	if r.size <= tg.MaxReadLimit && (r.decrypt == nil || tgcrypto.StoredSize(r.size) <= tg.MaxReadLimit) {
		return nil
	}
	settings, err := s.settings(ctx)
	if err != nil {
		return err
	}
	r.prefetch = int(settingValue(settings, "download-prefetch", int64(4)))
	if slices.ContainsFunc(r.parts, func(p downloadPart) bool { return p.bots == 0 }) {
		// Only a person's own session can read this file. Go easy on it.
		r.prefetch = min(r.prefetch, 2)
	}
	if r.prefetch > 0 {
		r.ahead = make(map[windowKey]*pendingWindow, r.prefetch)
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
		p.readers, p.bots, err = s.channelReaders(ctx, p.channelID, p.account)
		if err != nil {
			return nil, err
		}
	}
	return parts, nil
}

// accountGroup lists accounts of a channel, bots first.
type accountGroup struct {
	ids  []tg.AccountID
	bots int // how many of ids are bots
}

// channelAccounts returns the accounts that may write to or maintain a
// channel now. Paused accounts are never among them.
func (s *server) channelAccounts(ctx context.Context, channelID int64, fallback *int64, botsOnly bool) ([]tg.AccountID, error) {
	ready, _, err := s.channelGroups(ctx, channelID, fallback)
	if botsOnly {
		return ready.ids[:ready.bots], err
	}
	return ready.ids, err
}

// channelReaders returns the accounts to read a channel with in order of
// preference, and how many equally good bots lead the list. Telegram limits
// posts far more tightly than reads, so a pause usually stops only the former:
// a paused bot still comes before a person's own session, which bulk reads
// could get banned.
func (s *server) channelReaders(ctx context.Context, channelID int64, fallback *int64) ([]tg.AccountID, int, error) {
	ready, paused, err := s.channelGroups(ctx, channelID, fallback)
	bots := ready.bots
	if bots == 0 {
		bots = paused.bots
	}
	return slices.Concat(ready.ids[:ready.bots], paused.ids[:paused.bots],
		ready.ids[ready.bots:], paused.ids[paused.bots:]), bots, err
}

// channelGroups returns the enabled accounts with access to a channel, split
// into those available now and those paused.
func (s *server) channelGroups(ctx context.Context, channelID int64, fallback *int64) (ready, paused accountGroup, err error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT a.id, a.kind = 'bot', a.paused_until FROM accounts a
		JOIN account_channels ac ON ac.account_id = a.id
		JOIN channels c ON c.id = ac.channel_id AND c.owner_user_id = a.owner_user_id
		WHERE c.id = ? AND ac.is_admin = TRUE AND a.enabled = TRUE
		AND (a.kind = 'bot' OR a.is_premium = TRUE)
		ORDER BY CASE WHEN a.kind = 'bot' THEN 0 WHEN a.id = ? THEN 1 ELSE 2 END, a.id`), channelID, fallback)
	if err != nil {
		return ready, paused, err
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var id tg.AccountID
		var bot bool
		var until nullableTime
		if err := rows.Scan(&id, &bot, &until); err != nil {
			return accountGroup{}, accountGroup{}, err
		}
		group := &ready
		if until.value != nil && until.value.After(now) {
			group = &paused
		}
		group.ids = append(group.ids, id)
		if bot {
			group.bots++
		}
	}
	return ready, paused, rows.Err()
}

// channelPause returns when the first paused account of a channel becomes
// available, or the zero time if none is paused.
func (s *server) channelPause(ctx context.Context, channelID int64, botsOnly bool) (time.Time, error) {
	var until time.Time
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT a.paused_until FROM accounts a
		JOIN account_channels ac ON ac.account_id = a.id
		JOIN channels c ON c.id = ac.channel_id AND c.owner_user_id = a.owner_user_id
		WHERE c.id = ? AND ac.is_admin = TRUE AND a.enabled = TRUE
		AND (a.kind = 'bot' OR (? = FALSE AND a.is_premium = TRUE)) AND a.paused_until > ?
		ORDER BY a.paused_until LIMIT 1`), channelID, botsOnly, time.Now().UTC()).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return until, err
}

// checkReaders reports a part that no account can read now, before a response
// with its bytes is started.
func (s *server) checkReaders(ctx context.Context, p downloadPart) error {
	until := s.reads.allFlooded(p.readers)
	if len(p.readers) == 0 {
		var err error
		if until, err = s.channelPause(ctx, p.channelID, false); err != nil {
			return err
		}
		if until.IsZero() {
			return io.ErrUnexpectedEOF
		}
	}
	if !until.IsZero() {
		return accounts.ErrNoAccount{RetryAt: until}
	}
	return nil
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
	reader := &downloadReader{ctx: ctx, storage: s.storage, router: s.router, reads: &s.reads, size: n.Size,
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
		if p.offset != end || p.size <= 0 {
			return n, nil, io.ErrUnexpectedEOF
		}
		if err := s.checkReaders(ctx, p); err != nil {
			return n, nil, err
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
	defer func() { cancel(); reader.Close() }()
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
