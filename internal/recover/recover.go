// Package recover rebuilds drive metadata from self-describing Telegram
// documents. It verifies every stored part before inserting file records.
package recover

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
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
	Files   int
	Skipped int
}

type document struct {
	tg.Message
	meta   caption.Meta
	plain  int64
	header []byte
}

type group struct {
	parts map[int]*document
	bad   bool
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

	files := make(map[string]*group)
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
		g := files[meta.ID]
		if g == nil {
			g = &group{parts: make(map[int]*document)}
			files[meta.ID] = g
		}
		if g.parts[meta.Part] != nil {
			g.bad = true
		}
		g.parts[meta.Part] = doc
	}
	if master != nil && opts.SaveKey != nil {
		if err := opts.SaveKey(*master); err != nil {
			return result, err
		}
	}
	uids := make([]string, 0, len(files))
	for uid := range files {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	for _, uid := range uids {
		group := files[uid]
		first := group.parts[1]
		if group.bad || first == nil || len(group.parts) != first.meta.Parts {
			result.Skipped++
			continue
		}
		var parts []*document
		latest := first
		var offset int64
		valid := true
		for no := 1; no <= first.meta.Parts; no++ {
			p := group.parts[no]
			if p == nil || p.meta.User != first.meta.User ||
				p.meta.Size != first.meta.Size || p.meta.MTime != first.meta.MTime ||
				p.meta.Encrypted != first.meta.Encrypted || p.meta.Parts != first.meta.Parts || p.meta.Offset != offset {
				valid = false
				break
			}
			next := first.meta.Size
			if no < first.meta.Parts {
				if group.parts[no+1] == nil {
					valid = false
					break
				}
				next = group.parts[no+1].meta.Offset
				if next%contenthash.SegmentSize != 0 {
					valid = false
					break
				}
			}
			p.plain = next - offset
			if p.plain <= 0 || next > first.meta.Size {
				valid = false
				break
			}
			offset = next
			parts = append(parts, p)
			if captionTime(p).After(captionTime(latest)) {
				latest = p
			}
		}
		if !valid || offset != first.meta.Size {
			result.Skipped++
			continue
		}
		// A caption sync can stop between parts. Use the same revision
		// for all mutable metadata, leaving part-specific fields intact.
		first.meta.Path = latest.meta.Path
		first.meta.Starred = latest.meta.Starred
		first.meta.Archived = latest.meta.Archived
		first.meta.Hidden = latest.meta.Hidden
		if first.meta.Encrypted && master == nil {
			return result, errors.New("encrypted content requires a passphrase and a matching vault message")
		}
		for _, p := range parts {
			verified, err := verify(ctx, storage, acct, p, master)
			if err != nil {
				return result, err
			}
			if !verified {
				valid = false
				break
			}
		}
		if !valid {
			result.Skipped++
			continue
		}
		err := database.InTx(ctx, func(tx *sql.Tx) error {
			return insert(ctx, database, tx, parts, tops, vaultMessages)
		})
		if errors.Is(err, errCollision) {
			result.Skipped++
			continue
		}
		if err != nil {
			return result, err
		}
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

func captionTime(d *document) time.Time {
	if d.EditedAt != nil {
		return *d.EditedAt
	}
	return d.Date
}

func retry(ctx context.Context, call func() error) error {
	for {
		err := call()
		var flood tg.FloodWait
		if !errors.As(err, &flood) {
			return err
		}
		timer := time.NewTimer(flood.RetryDelay())
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func verify(ctx context.Context, storage tg.Storage, acct tg.AccountID, doc *document, master *tgcrypto.MasterKey) (bool, error) {
	if doc.plain <= 0 || doc.plain > int64(tg.PremiumMaxPieces)*tg.PieceSize || doc.Size > int64(tg.PremiumMaxPieces)*tg.PieceSize {
		return false, nil
	}
	header := doc.meta.Encrypted && doc.meta.Part == 1
	hasher, err := contenthash.NewSegmentHasher(doc.plain, doc.meta.Encrypted, header, nil)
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
	for off := int64(0); off < doc.Size; off += tg.MaxReadLimit {
		var data []byte
		if err := retry(ctx, func() error {
			var err error
			data, err = storage.ReadRange(ctx, acct, doc.Ref, off, tg.MaxReadLimit)
			return err
		}); err != nil {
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

var errCollision = errors.New("recovered metadata conflicts with another file")

func insert(ctx context.Context, d *db.DB, tx *sql.Tx, parts []*document, tops map[int64]int, vaults map[int64]int) error {
	first := parts[0]
	m := first.meta
	now := time.Now().UTC()
	var owner int64
	err := tx.QueryRowContext(ctx, d.Rebind(`INSERT INTO users (username,password_hash,role,created_at,disabled_at)
		VALUES (?, '', 'user', ?, ?) ON CONFLICT (username) DO UPDATE SET username = excluded.username RETURNING id`),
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
