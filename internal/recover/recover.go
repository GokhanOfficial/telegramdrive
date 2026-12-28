// Package recover rebuilds drive metadata from self-describing Telegram
// documents. It verifies every stored part before inserting file records.
package recover

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

type Options struct {
	Channels []int64
	// Tops optionally supplies exact high-water marks. Otherwise the
	// storage is probed and a read-only approximate result is rejected.
	Tops       map[int64]int
	Passphrase string
	// SaveKey persists the verified master key before importing metadata.
	SaveKey func(tgcrypto.MasterKey) error
}

type Result struct {
	Files int
	// Superseded counts older files whose path belongs to a newer recovered
	// file, usually overwritten versions still in the trash. They are neither
	// verified nor imported, and their messages stay in the channel.
	Superseded int
	// Skipped counts invalid, incomplete or conflicting entries.
	Skipped int
}

type document struct {
	tg.Message
	meta   caption.Meta
	plain  int64
	header []byte
}

// file is a complete set of parts. Each part lists its messages with the
// authoritative one first.
type file struct {
	parts  [][]*document
	latest *document // newest caption
}

func Run(ctx context.Context, database *db.DB, storage tg.Storage, acct tg.AccountID, opts Options) (Result, error) {
	var result Result
	var documents []*document
	var master *tgcrypto.MasterKey
	var vaultText string
	tops := make(map[int64]int)
	vaultMessages := make(map[int64]int)
	testedVaults := make(map[string]bool)
	for _, channel := range opts.Channels {
		if channel <= 0 {
			return result, errors.New("recovery requires bare Telegram channel IDs")
		}
		if _, seen := tops[channel]; seen {
			continue
		}
		top, ok := opts.Tops[channel]
		if !ok {
			var err error
			if err := retry(ctx, func() error {
				top, err = tg.ProbeTopMessageID(ctx, storage, acct, tg.Peer{ChannelID: channel})
				return err
			}); err != nil {
				return result, fmt.Errorf("find channel %d high-water mark: %w", channel, err)
			}
		}
		tops[channel] = top
		for start := 1; start <= top; start += 100 {
			ids := make([]int, 0, 100)
			for id := start; id <= min(top, start+99); id++ {
				ids = append(ids, id)
			}
			var messages []tg.Message
			if err := retry(ctx, func() error {
				var err error
				messages, err = storage.GetMessages(ctx, acct, channel, ids)
				return err
			}); err != nil {
				return result, fmt.Errorf("read channel %d at message %d: %w", channel, start, err)
			}
			for _, message := range messages {
				if message.HasDocument {
					if strings.Contains(message.Caption, "\n#tgd1 ") || strings.HasPrefix(message.Caption, "#tgd1e ") {
						documents = append(documents, &document{Message: message})
					}
					continue
				}
				if opts.Passphrase == "" || !strings.HasPrefix(message.Text, "#tgdvault1 ") {
					continue
				}
				if message.Text == vaultText {
					vaultMessages[channel] = message.Ref.MessageID
					continue
				}
				if testedVaults[message.Text] {
					continue
				}
				vault, err := tgcrypto.DecodeVaultBlob(message.Text)
				if err != nil || vault.KDF.MemoryKiB > 256<<10 || vault.KDF.Time > 8 {
					continue
				}
				if len(testedVaults) >= 32 {
					return result, errors.New("too many distinct vault messages in recovery channels")
				}
				testedVaults[message.Text] = true
				key, err := tgcrypto.UnwrapMasterKey(vault, opts.Passphrase)
				if err != nil {
					continue
				}
				if master != nil && *master != key {
					return result, errors.New("channels contain different master keys")
				}
				master = &key
				vaultText = message.Text
				vaultMessages[channel] = message.Ref.MessageID
			}
		}
	}

	files := make(map[string]map[int][]*document)
	for _, doc := range documents {
		meta, err := caption.Parse(doc.Caption, master)
		if err != nil {
			if strings.HasPrefix(doc.Caption, "#tgd1e ") && master == nil {
				return result, errors.New("encrypted captions require a passphrase and a matching vault message")
			}
			result.Skipped++
			continue
		}
		uid, uidErr := hex.DecodeString(meta.ID)
		if uidErr != nil || len(uid) != 16 || strings.ToLower(meta.ID) != meta.ID || meta.MTime < -62135596800 ||
			meta.MTime > 253402300799 || meta.Size > 8<<40 {
			result.Skipped++
			continue
		}
		doc.meta = meta
		if files[meta.ID] == nil {
			files[meta.ID] = make(map[int][]*document)
		}
		files[meta.ID][meta.Part] = append(files[meta.ID][meta.Part], doc)
	}
	if master != nil && opts.SaveKey != nil {
		if err := opts.SaveKey(*master); err != nil {
			return result, err
		}
	}
	// Import the newest captions first: every way to take a path (upload,
	// rename, restore) writes the caption after anything still in the trash
	// had that path, so the first file to verify there is the live one.
	order := make([]*file, 0, len(files))
	for _, parts := range files {
		if f := assemble(parts); f != nil {
			order = append(order, f)
		} else {
			result.Skipped++
		}
	}
	slices.SortFunc(order, func(a, b *file) int { return newestFirst(a.latest, b.latest) })
	paths := make(claims)
	for _, f := range order {
		meta := f.parts[0][0].meta
		if paths.conflict(meta.User, meta.Path) {
			result.Superseded++
			continue
		}
		if meta.Encrypted && master == nil {
			return result, errors.New("encrypted content requires a passphrase and a matching vault message")
		}
		parts, err := verifyFile(ctx, storage, acct, f, master)
		if err != nil {
			return result, err
		}
		if parts == nil {
			result.Skipped++
			continue
		}
		err = database.InTx(ctx, func(tx *sql.Tx) error {
			return insert(ctx, database, tx, parts, tops, vaultMessages)
		})
		if errors.Is(err, errCollision) {
			result.Skipped++
			continue
		}
		if err != nil {
			return result, err
		}
		paths.add(meta.User, meta.Path)
		result.Files++
	}
	value := []byte("null")
	if vaultText != "" {
		value, _ = json.Marshal(vaultText)
	}
	_, err := database.ExecContext(ctx, database.Rebind(`INSERT INTO settings (key,value_json,updated_at)
		VALUES ('setup.vault',?,?) ON CONFLICT (key) DO NOTHING`), string(value), time.Now().UTC())
	return result, err
}

// assemble orders the messages of one file by part and checks that their
// captions describe a complete file. It returns nil if they do not.
func assemble(messages map[int][]*document) *file {
	if len(messages[1]) == 0 {
		return nil
	}
	for _, copies := range messages {
		orderCopies(copies)
	}
	first := messages[1][0]
	if len(messages) != first.meta.Parts {
		return nil
	}
	f := &file{latest: first}
	var offset int64
	for no := 1; no <= first.meta.Parts; no++ {
		if len(messages[no]) == 0 {
			return nil
		}
		p := messages[no][0]
		if p.meta.User != first.meta.User ||
			p.meta.Size != first.meta.Size || p.meta.Encrypted != first.meta.Encrypted || p.meta.Parts != first.meta.Parts || p.meta.Offset != offset {
			return nil
		}
		next := first.meta.Size
		if no < first.meta.Parts {
			if len(messages[no+1]) == 0 {
				return nil
			}
			next = messages[no+1][0].meta.Offset
			if next%contenthash.SegmentSize != 0 {
				return nil
			}
		}
		p.plain = next - offset
		if p.plain <= 0 || next > first.meta.Size {
			return nil
		}
		offset = next
		f.parts = append(f.parts, messages[no])
		if captionTime(p).After(captionTime(f.latest)) {
			f.latest = p
		}
	}
	// A caption sync can stop between parts. Use the same revision
	// for all mutable metadata, leaving part-specific fields intact.
	first.meta.Path = f.latest.meta.Path
	first.meta.MTime = f.latest.meta.MTime
	first.meta.Starred = f.latest.meta.Starred
	first.meta.Archived = f.latest.meta.Archived
	first.meta.Hidden = f.latest.meta.Hidden
	return f
}

// orderCopies puts the message that speaks for a repeated part first. The
// newest caption wins, but forwarding a message copies its caption and must
// not make an old version look new, so the earliest message with that caption
// is the one used, and the others are only fallbacks for its content.
func orderCopies(copies []*document) {
	slices.SortFunc(copies, newestFirst)
	original := 0
	for i, doc := range copies {
		if doc.Caption == copies[0].Caption {
			original = i
		}
	}
	copies[0], copies[original] = copies[original], copies[0]
}

// newestFirst compares by the time the caption was written. Telegram dates
// have a resolution of one second; within one second and channel the later
// message is the newer one. The order between channels is only deterministic.
func newestFirst(a, b *document) int {
	return cmp.Or(captionTime(b).Compare(captionTime(a)),
		cmp.Compare(b.Ref.Channel, a.Ref.Channel), cmp.Compare(b.Ref.MessageID, a.Ref.MessageID))
}

// claims holds the paths taken by recovered files. The value is true for a
// file and false for a folder.
type claims map[[2]string]bool

// conflict reports whether a file at path would need a name that is taken.
func (c claims) conflict(user, path string) bool {
	if _, taken := c[[2]string{user, path}]; taken {
		return true
	}
	for i := strings.LastIndexByte(path, '/'); i > 0; i = strings.LastIndexByte(path[:i], '/') {
		if c[[2]string{user, path[:i]}] {
			return true
		}
	}
	return false
}

func (c claims) add(user, path string) {
	c[[2]string{user, path}] = true
	for i := strings.LastIndexByte(path, '/'); i > 0; i = strings.LastIndexByte(path[:i], '/') {
		c[[2]string{user, path[:i]}] = false
	}
}

func captionTime(d *document) time.Time {
	if d.EditedAt != nil {
		return *d.EditedAt
	}
	return d.Date
}

// Other failures than a FloodWait are tried retryAttempts times, with waits
// that double from retryBackoff up to maxRetryBackoff.
const (
	retryAttempts   = 5
	maxRetryBackoff = 30 * time.Second
)

var retryBackoff = 2 * time.Second

// permanent reports an error that the same call would meet again. A timeout
// inside a call is not one; retry checks the caller's own context.
func permanent(err error) bool {
	for _, target := range []error{tg.ErrNotFound, tg.ErrForbidden, tg.ErrAuthRevoked, tg.ErrBadRange, tg.ErrProbeApproximate} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func retry(ctx context.Context, call func() error) error {
	backoff := retryBackoff
	for attempt := 1; ; {
		err := call()
		if err == nil || ctx.Err() != nil {
			return err
		}
		var wait time.Duration
		var flood tg.FloodWait
		switch {
		case errors.As(err, &flood):
			wait = flood.RetryDelay()
		case permanent(err) || attempt >= retryAttempts:
			return err
		default:
			wait = backoff
			backoff = min(2*backoff, maxRetryBackoff)
			attempt++
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// verifyFile returns one message with the expected content for each part, or
// nil if a part has none.
func verifyFile(ctx context.Context, storage tg.Storage, acct tg.AccountID, f *file, master *tgcrypto.MasterKey) ([]*document, error) {
	parts := make([]*document, 0, len(f.parts))
	for _, copies := range f.parts {
		found := false
		for _, candidate := range copies {
			doc := *candidate
			doc.meta, doc.plain = copies[0].meta, copies[0].plain
			var err error
			if found, err = verify(ctx, storage, acct, &doc, master); err != nil {
				return nil, err
			}
			if found {
				parts = append(parts, &doc)
				break
			}
		}
		if !found {
			return nil, nil
		}
	}
	return parts, nil
}

func verify(ctx context.Context, storage tg.Storage, acct tg.AccountID, doc *document, master *tgcrypto.MasterKey) (bool, error) {
	if doc.plain <= 0 || doc.plain > int64(tg.PremiumMaxPieces)*tg.PieceSize || doc.Size > int64(tg.PremiumMaxPieces)*tg.PieceSize {
		return false, nil
	}
	header := doc.meta.Encrypted && doc.meta.Part == 1
	hasher, err := contenthash.NewSegmentHasher(doc.plain, doc.meta.Encrypted, header)
	if err != nil {
		return false, err
	}
	want := doc.plain
	if doc.meta.Encrypted {
		want = tgcrypto.StoredSize(doc.plain)
		if !header {
			want -= tgcrypto.HeaderSize
		}
	}
	if doc.Size != want {
		return false, nil
	}
	next, stop := readWindows(ctx, storage, acct, doc)
	defer stop()
	for off := int64(0); off < doc.Size; off += tg.MaxReadLimit {
		data, err := next()
		if errors.Is(err, tg.ErrNotFound) {
			return false, nil // deleted since the scan; another copy may be left
		} else if err != nil {
			return false, err
		}
		if int64(len(data)) != min(int64(tg.MaxReadLimit), doc.Size-off) {
			return false, nil
		}
		if header && off == 0 {
			doc.header = append([]byte(nil), data[:tgcrypto.HeaderSize]...)
			if _, err := tgcrypto.NewDecryptor(*master, doc.header); err != nil {
				return false, nil
			}
		}
		if _, err := hasher.Write(data); err != nil {
			return false, nil
		}
	}
	sum, err := hasher.Sum()
	// A server-side import has no prior digest to compare. Establish one
	// only after reading the entire size-checked plaintext document.
	if err == nil && !doc.meta.Encrypted && doc.meta.Parts == 1 && doc.meta.PartHash == caption.UnhashedPart && doc.meta.ContentHash == "" {
		doc.meta.PartHash = contenthash.Hex(sum)
		doc.meta.ContentHash = doc.meta.PartHash
	}
	return err == nil && contenthash.Hex(sum) == doc.meta.PartHash, nil
}

// readWindows reads doc from its start, up to tg.MaxConcurrentReads windows at
// once. next returns them in order and must not be called after the last one.
// stop cancels the reads still running and waits for them.
func readWindows(ctx context.Context, storage tg.Storage, acct tg.AccountID, doc *document) (next func() ([]byte, error), stop func()) {
	type result struct {
		data []byte
		err  error
	}
	ctx, cancel := context.WithCancel(ctx)
	ref, size := doc.Ref, doc.Size
	var running sync.WaitGroup
	var pending []chan result // in the order of their windows
	var started int64
	next = func() ([]byte, error) {
		for ; started < size && len(pending) < tg.MaxConcurrentReads; started += tg.MaxReadLimit {
			off, window := started, make(chan result, 1)
			pending = append(pending, window)
			running.Go(func() {
				var r result
				r.err = retry(ctx, func() (err error) {
					r.data, err = storage.ReadRange(ctx, acct, ref, off, tg.MaxReadLimit)
					return err
				})
				window <- r
			})
		}
		r := <-pending[0]
		pending = pending[1:]
		return r.data, r.err
	}
	return next, func() {
		cancel()
		running.Wait()
	}
}

var errCollision = errors.New("recovered metadata conflicts with another file")

func insert(ctx context.Context, d *db.DB, tx *sql.Tx, parts []*document, tops map[int64]int, vaults map[int64]int) error {
	first := parts[0]
	m := first.meta
	now := time.Now().UTC()
	var owner int64
	err := tx.QueryRowContext(ctx, d.Rebind(`INSERT INTO users (username,role,created_at,disabled_at)
		VALUES (?, 'user', ?, ?) ON CONFLICT (username) DO UPDATE SET username = excluded.username RETURNING id`),
		m.User, now, now).Scan(&owner)
	if err != nil {
		return err
	}
	segments := strings.Split(strings.TrimPrefix(m.Path, "/"), "/")
	parent := int64(0)
	for _, component := range segments[:len(segments)-1] {
		var uid [16]byte
		rand.Read(uid[:])
		var target *int64
		if parent != 0 {
			target = &parent
		}
		var folder int64
		err := tx.QueryRowContext(ctx, d.Rebind(`INSERT INTO nodes (uid,user_id,parent_id,name,name_fold,kind,created_at,modified_at)
			VALUES (?,?,?,?,?, 'dir',?,?) ON CONFLICT DO NOTHING RETURNING id`), hex.EncodeToString(uid[:]), owner, target, component, textfold.FoldName(component), now, now).Scan(&folder)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, d.Rebind(`SELECT id FROM nodes WHERE user_id = ? AND COALESCE(parent_id,0) = ?
				AND name = ? AND kind = 'dir' AND trashed_at IS NULL`), owner, parent, component).Scan(&folder)
			if errors.Is(err, sql.ErrNoRows) {
				return errCollision
			}
		}
		if err != nil {
			return err
		}
		parent = folder
	}
	var id int64
	var target *int64
	if parent != 0 {
		target = &parent
	}
	name := segments[len(segments)-1]
	err = tx.QueryRowContext(ctx, d.Rebind(`INSERT INTO nodes
		(uid,user_id,parent_id,name,name_fold,kind,size,encrypted,enc_header,content_hash,created_at,modified_at,is_starred,is_archived,is_hidden)
		VALUES (?,?,?,?,?,'file',?,?,?,NULLIF(?,''),?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING id`),
		m.ID, owner, target, name, textfold.FoldName(name), m.Size, m.Encrypted, first.header, m.ContentHash, now, time.Unix(m.MTime, 0).UTC(),
		m.Starred, m.Archived, m.Hidden).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return errCollision
	}
	if err != nil {
		return err
	}
	for _, p := range parts {
		var channelID, channelOwner int64
		var vaultID *int
		if v, ok := vaults[p.Ref.Channel]; ok {
			vaultID = &v
		}
		err := tx.QueryRowContext(ctx, d.Rebind(`INSERT INTO channels (telegram_id,title,owner_user_id,
			max_message_id,is_vault_published,vault_message_id,created_at) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT (telegram_id) DO UPDATE SET telegram_id = excluded.telegram_id RETURNING id,owner_user_id`),
			p.Ref.Channel, fmt.Sprintf("telegramdrive-%s (%d)", m.User, p.Ref.Channel), owner, tops[p.Ref.Channel], vaultID != nil, vaultID, now).
			Scan(&channelID, &channelOwner)
		if err != nil {
			return err
		}
		if channelOwner != owner {
			return errCollision
		}
		if _, err := tx.ExecContext(ctx, d.Rebind(`INSERT INTO file_parts
			(node_id,part_no,channel_id,message_id,plain_offset,plain_size,stored_size,part_hash)
			VALUES (?,?,?,?,?,?,?,?)`), id, p.meta.Part, channelID, p.Ref.MessageID, p.meta.Offset, p.plain, p.Size, p.meta.PartHash); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, d.Rebind("UPDATE channels SET message_count = message_count + 1 WHERE id = ?"), channelID); err != nil {
			return err
		}
	}
	return nil
}
