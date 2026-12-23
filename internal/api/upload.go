package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zeebo/blake3"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/plan"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const (
	uploadTTL      = 7 * 24 * time.Hour
	plainChunkSize = 2 * contenthash.SegmentSize
)

type upload struct {
	importItem             int64
	purgeReplaced          bool
	editModified           *time.Time // editor saves purge the previous version on publication
	createdDirs            []int64    // parents a verify-deferred stream created, top down
	ChunkBytes             *int64
	CopySource, Replace    *int64
	ContentHash            *string
	S3ETag                 string
	ID                     int64
	UID, Name, MIME, State string
	Owner                  int64
	Parent                 *int64
	Size                   int64
	MTime, Expires         time.Time
	Encrypted              bool
	Header, Expected       []byte
}

type uploadPart struct {
	No                          int        `json:"no"`
	Offset                      int64      `json:"offset"`
	Size                        int64      `json:"size"`
	Stored                      int64      `json:"-"`
	Class                       plan.Class `json:"-"`
	Account, Channel, Message   *int64
	Hash                        *string
	FileID                      int64
	Pieces, ConfirmedPieces     int
	PlainDigests, StoredDigests []byte
	Sending                     bool
	SendFloor, SendScanNext     *int64
	ChunkConfirmed              int64
}

var (
	errQuota         = errors.New("user quota exceeded")
	errSetupRequired = errors.New("complete server setup first")
)

func (u upload) chunkSize() int64 {
	if u.ChunkBytes != nil {
		return *u.ChunkBytes
	}
	return plainChunkSize
}

func (p uploadPart) confirmed(u upload) int64 {
	if p.Message != nil {
		return p.Size
	}
	confirmed := p.ChunkConfirmed
	for confirmed+contenthash.SegmentSize < p.Size {
		next := confirmed + contenthash.SegmentSize
		stored := next
		if u.Encrypted {
			stored += next / tgcrypto.BlockSize * tgcrypto.TagSize
			if p.No == 1 {
				stored += tgcrypto.HeaderSize
			}
		}
		if stored > int64(p.ConfirmedPieces)*tg.PieceSize {
			break
		}
		confirmed = next
	}
	return confirmed
}

func (s *server) uploadByID(ctx context.Context, owner, id int64) (upload, error) {
	u := upload{ID: id, Owner: owner}
	var lease string
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT uid, parent_id, name, size, COALESCE(mime, ''),
		mtime, expires_at, state, encrypted, enc_header, expected_hashes, copy_source_id, content_hash, chunk_bytes, replace_node_id, purge_replaced, COALESCE(s3_etag, ''), COALESCE(lease_owner, '')
		FROM upload_sessions WHERE id = ? AND user_id = ?`), id, owner).
		Scan(&u.UID, &u.Parent, &u.Name, &u.Size, &u.MIME, &u.MTime, &u.Expires, &u.State, &u.Encrypted, &u.Header, &u.Expected, &u.CopySource, &u.ContentHash, &u.ChunkBytes, &u.Replace, &u.purgeReplaced, &u.S3ETag, &lease)
	if value, ok := strings.CutPrefix(lease, "import:"); err == nil && ok {
		u.importItem, err = strconv.ParseInt(value, 10, 64)
	}
	return u, err
}

func (s *server) uploadParts(ctx context.Context, id int64) ([]uploadPart, error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT part_no, plain_offset, plain_size, stored_size,
		route_class, account_id, channel_id, message_id, part_hash, tg_file_id, pieces_total, pieces_confirmed, plain_digests, segment_digests, sending, send_floor, send_scan_next, chunk_confirmed
		FROM upload_parts WHERE upload_id = ? ORDER BY part_no`), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	parts := make([]uploadPart, 0)
	for rows.Next() {
		var p uploadPart
		if err := rows.Scan(&p.No, &p.Offset, &p.Size, &p.Stored, &p.Class, &p.Account, &p.Channel,
			&p.Message, &p.Hash, &p.FileID, &p.Pieces, &p.ConfirmedPieces, &p.PlainDigests, &p.StoredDigests, &p.Sending, &p.SendFloor, &p.SendScanNext, &p.ChunkConfirmed); err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	return parts, rows.Err()
}

func (s *server) createUpload(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	var body struct {
		Parent   string   `json:"parent_id"`
		Conflict string   `json:"conflict"`
		Name     string   `json:"name"`
		Size     int64    `json:"size"`
		MTime    int64    `json:"mtime"`
		Segments []string `json:"segment_hashes"`
	}
	if !decodeLimited(w, r, &body, 4<<20) {
		return
	}
	parent, err := strconv.ParseInt(body.Parent, 10, 64)
	if !validConflict(body.Conflict, false) || err != nil || parent < 0 || caption.ValidateName(body.Name) != nil || body.Size < 0 ||
		body.Size > maxUploadSize || body.MTime < -62135596800 || body.MTime > 253402300799 {
		problem(w, http.StatusBadRequest, "invalid_upload", "Invalid destination, size, modification time or conflict policy")
		return
	}
	if len(body.Segments) > 0 && int64(len(body.Segments)) != (body.Size+contenthash.SegmentSize-1)/contenthash.SegmentSize {
		problem(w, http.StatusBadRequest, "invalid_hash", "Expected one digest per plaintext segment")
		return
	}
	var expected []byte
	for _, value := range body.Segments {
		hash, err := hex.DecodeString(value)
		if err != nil || len(hash) != 32 {
			problem(w, http.StatusBadRequest, "invalid_hash", "Invalid segment digest")
			return
		}
		expected = append(expected, hash...)
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	u, parts, completed, err := s.beginUpload(r.Context(), owner, uploadRequest{
		conflict: body.Conflict, parent: parent, name: body.Name, size: body.Size, mtime: time.Unix(body.MTime, 0).UTC(), expected: expected,
		parallel: true,
	})
	if err != nil {
		uploadProblem(w, r, err)
		return
	}
	if u.Size == 0 {
		respond(w, http.StatusOK, map[string]any{"status": "completed", "node": completed, "deduplicated": false})
		return
	}
	if u.CopySource != nil {
		s.copyInRequest(w, r, u)
		return
	}
	planned := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		planned = append(planned, map[string]any{"no": part.No, "offset": part.PlainOffset, "size": part.PlainSize})
	}
	respond(w, http.StatusCreated, map[string]any{"status": "pending", "upload_id": strconv.FormatInt(u.ID, 10),
		"parts": planned, "chunk_size": u.chunkSize(), "expires_at": u.Expires})
}

// planLimits is replaced in tests, which cannot use files of 512 MiB.
var planLimits = plan.DefaultLimits

type uploadRequest struct {
	telegramImport *importTask
	conflict       string
	edit           *node
	parent         int64
	name           string
	size           int64
	mtime          time.Time
	expected       []byte
	mime           string
	path           []string // nil selects the HTTP API's numeric parent and name
	overwrite      bool
	createParents  bool
	s3ETag         string
	streamOwner    string
	// parallel plans large files as several parts for a client that uploads
	// parts concurrently (the resumable browser API). Single-stream protocol
	// uploads write parts one after another and keep the plain plan.
	parallel bool
	// staged replaces the body of uploadWhole when the whole file is on disk
	// already. Its parts are planned and sent like parallel ones.
	staged stagedBody
	// verify runs once a streamed body has been read to its end and before
	// any part is posted to Telegram. It returns the S3 ETag, if the stream
	// determines it.
	verify func() (string, error)
}

func (s *server) beginUpload(ctx context.Context, owner int64, req uploadRequest) (upload, []plan.Part, node, error) {
	now := time.Now().UTC()
	defs, err := s.settings(ctx)
	if err != nil {
		return upload{}, nil, node{}, err
	}
	chunkBytes := settingValue(defs, "chunk-bytes", int64(plainChunkSize))
	limits := planLimits()
	// The spike validated the 4000-piece path. Keep the stored-size cap
	// for new plans until Premium uploads and reads beyond it are measured.
	limits.PremiumMaxStored = limits.BotMaxStored
	limits.SplitPartStored = settingValue(defs, "part-bytes", limits.SplitPartStored)
	var encryption string
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT value_json FROM settings WHERE key = ?"), encryptionSetting).Scan(&encryption); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = errSetupRequired
		}
		return upload{}, nil, node{}, err
	}
	encrypted := encryption != "null"
	if task := req.telegramImport; task != nil {
		if task.encrypt && !encrypted {
			return upload{}, nil, node{}, errSetupRequired
		}
		encrypted = task.encrypt
	}
	var header []byte
	if encrypted && (req.size != 0 || req.edit != nil) {
		key, err := s.masterKey()
		if err == nil && req.size != 0 {
			header, err = tgcrypto.NewFileHeader(key)
		}
		if err != nil {
			return upload{}, nil, node{}, err
		}
	}
	var uid [16]byte
	rand.Read(uid[:])
	u := upload{UID: hex.EncodeToString(uid[:]), Owner: owner, MIME: req.mime, Name: req.name,
		Size: req.size, MTime: req.mtime, Expires: now.Add(uploadTTL),
		State: "uploading", S3ETag: req.s3ETag, Encrypted: encrypted, Header: header, Expected: req.expected, ChunkBytes: &chunkBytes}
	if task := req.telegramImport; task != nil {
		u.importItem = task.id
	}
	var parts []plan.Part
	var completed node
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		parent := req.parent
		if req.edit != nil {
			id := nodeID(*req.edit)
			u.Replace, u.editModified = &id, &req.edit.Modified
			if req.edit.Parent != nil {
				parent, _ = strconv.ParseInt(*req.edit.Parent, 10, 64)
			}
			u.Name, u.MIME = req.edit.Name, req.edit.MIME
		} else if req.path != nil {
			d := protocolDrive{s: s, owner: owner}
			var err error
			var created *[]int64
			if req.verify != nil {
				u.createdDirs, created = nil, &u.createdDirs
			}
			parent, u.Name, err = d.createParent(ctx, tx, req.path, req.createParents, created)
			if err != nil {
				return err
			}
			n, err := s.childNode(ctx, tx, owner, parent, u.Name)
			if err == nil {
				if !req.overwrite {
					return errPrecondition
				}
				if n.Kind != "file" {
					return errCollection
				}
				id := nodeID(n)
				u.Replace = &id
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		} else if req.conflict == "replace" || req.conflict == "keep_both" {
			name, replace, err := s.resolveConflict(ctx, tx, owner, parent, node{Name: u.Name, Kind: "file"}, req.conflict)
			if err != nil {
				return err
			}
			u.Name, u.Replace, u.purgeReplaced = name, replace, replace != nil
		}
		if parent != 0 {
			u.Parent = &parent
		}
		if req.streamOwner != "" && req.telegramImport == nil {
			// A whole-body client retries from byte zero after a process
			// restart. Leave phase 1 sessions and current streams alone.
			query := `UPDATE upload_sessions SET state = 'cancelled', updated_at = ?
				WHERE user_id = ? AND COALESCE(parent_id, 0) = ? AND name = ? AND state = 'uploading'
				AND lease_owner LIKE 'protocol:%' AND lease_owner <> ?`
			if s.db.Dialect == db.Postgres {
				// A different process may still be streaming. Don't wait for
				// its upload lock while holding the owner's tree lock.
				query += " AND pg_try_advisory_xact_lock(-id)"
			}
			result, err := tx.ExecContext(ctx, s.db.Rebind(query), now, owner, parent, u.Name, req.streamOwner)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count != 0 {
				if _, err := s.jobs.EnqueueTx(ctx, tx, expiredUploadJob, nil, jobs.Dedupe(expiredUploadJob)); err != nil {
					return err
				}
			}
		}
		if err := s.reserveUploadName(ctx, tx, u, parent); err != nil {
			return err
		}
		quota, used, err := s.uploadQuota(ctx, tx, owner, now)
		if err != nil {
			return err
		}
		if quota != nil && u.Size > *quota-used {
			return errQuota
		}
		var eligible, premium bool
		var uploaders int
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT COUNT(*) > 0, COUNT(CASE WHEN a.kind = 'user' AND a.is_premium = TRUE THEN 1 END) > 0,
			COUNT(DISTINCT a.id)
			FROM channels c JOIN account_channels ac ON ac.channel_id = c.id JOIN accounts a ON a.id = ac.account_id AND a.owner_user_id = c.owner_user_id
			WHERE c.owner_user_id = ? AND c.active = TRUE AND ac.is_admin = TRUE AND a.enabled = TRUE
			AND (a.kind = 'bot' OR a.is_premium = TRUE)`), owner).Scan(&eligible, &premium, &uploaders); err != nil {
			return err
		}
		if u.Size != 0 && !eligible {
			return errSetupRequired
		}
		if len(u.Expected) != 0 && u.Size >= settingValue(defs, "dedup-min-bytes", int64(50_000_000)) {
			hash := fmt.Sprintf("%x", blake3.Sum256(u.Expected))
			sources, err := s.dedupSources(ctx, tx, u, hash)
			if err != nil {
				return err
			}
			for _, source := range sources {
				copied, err := s.beginCopy(ctx, tx, source, &u, now, settingValue(defs, "channel-max-messages", defaultChannelMaxMessages))
				if err != nil || copied {
					return err
				}
			}
		}
		ways := 1
		if req.parallel || req.staged != nil {
			ways = uploaders
			if ways > 1 && u.Size >= limits.ParallelMinSize {
				// More parts than the channels have room for could never be posted.
				room, err := s.channelRoom(ctx, tx, owner, settingValue(defs, "channel-max-messages", defaultChannelMaxMessages))
				if err != nil {
					return err
				}
				ways = int(min(int64(ways), room))
			}
		}
		parts, err = plan.PlanParallel(u.Size, u.Encrypted, premium, limits, ways)
		if err != nil {
			return err
		}
		if u.Size == 0 {
			hash := contenthash.Hex(contenthash.FromSegments(nil))
			completed, err = s.insertUploadedNode(ctx, tx, u, hash, now)
			return err
		}
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO upload_sessions
			(uid, user_id, parent_id, name, size, mime, encrypted, enc_header, mtime, state, created_at, updated_at, expires_at, expected_hashes, chunk_bytes, replace_node_id, purge_replaced, lease_owner, s3_etag)
			VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, '')) RETURNING id`),
			u.UID, owner, u.Parent, u.Name, u.Size, u.MIME, u.Encrypted, u.Header, u.MTime, u.State, now, now, u.Expires, u.Expected, u.ChunkBytes, u.Replace, u.purgeReplaced, req.streamOwner, u.S3ETag).Scan(&u.ID); err != nil {
			return err
		}
		for _, part := range parts {
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO upload_parts
				(upload_id, part_no, tg_file_id, pieces_total, plain_offset, plain_size, stored_size, route_class)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`), u.ID, part.No, s.storage.NewUploadID(), (part.StoredSize+tg.PieceSize-1)/tg.PieceSize,
				part.PlainOffset, part.PlainSize, part.StoredSize, part.Class); err != nil {
				return err
			}
		}
		return nil
	})
	return u, parts, completed, err
}

func (s *server) uploadQuota(ctx context.Context, tx *sql.Tx, owner int64, now time.Time) (*int64, int64, error) {
	var quota *int64
	var used int64
	err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT quota_bytes,
		COALESCE((SELECT SUM(size) FROM nodes WHERE user_id = u.id), 0) +
		COALESCE((SELECT SUM(size) FROM upload_sessions WHERE user_id = u.id AND state = 'uploading' AND expires_at > ?), 0)
		FROM users u WHERE id = ?`), now, owner).Scan(&quota, &used)
	return quota, used, err
}

func (s *server) reserveUploadName(ctx context.Context, tx *sql.Tx, u upload, parent int64) error {
	_, prefix, err := s.ancestors(ctx, tx, u.Owner, parent)
	if err != nil {
		return err
	}
	validate := caption.ValidatePath
	if u.Replace != nil {
		validate = caption.ValidateStoredPath
	}
	if err := validate(prefix + "/" + u.Name); err != nil {
		return err
	}
	n, err := s.childNode(ctx, tx, u.Owner, parent, u.Name)
	// An editor save must never turn into a create if the target moved
	// or was replaced while the request body was being read.
	if u.editModified != nil {
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !n.Modified.Equal(*u.editModified)) {
			return errPrecondition
		}
	}
	if err == nil && (u.Replace == nil || nodeID(n) != *u.Replace) {
		return errNameConflict
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	reserved, err := s.pendingName(ctx, tx, u.Owner, parent, u.Name)
	if err == nil && reserved {
		return errNameConflict
	}
	return err
}

// Include the destination flags in the initial post, even when a replacement
// is published by a resumed copy. The final transaction reads them again so
// concurrent flag changes are picked up by the normal caption sync.
func (s *server) encodeUploadCaption(ctx context.Context, u upload, m caption.Meta) (string, error) {
	m, err := s.uploadCaptionMeta(ctx, u, m)
	if err != nil {
		return "", err
	}
	return s.encodeCaption(ctx, m)
}

// uploadCaptionMeta carries a replaced file's flags over to its new version.
func (s *server) uploadCaptionMeta(ctx context.Context, u upload, m caption.Meta) (caption.Meta, error) {
	if u.Replace != nil {
		err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT is_starred, is_archived, is_hidden FROM nodes
			WHERE user_id = ? AND id = ? AND trashed_at IS NULL`), u.Owner, *u.Replace).
			Scan(&m.Starred, &m.Archived, &m.Hidden)
		if errors.Is(err, sql.ErrNoRows) {
			return m, errPrecondition
		}
		if err != nil {
			return m, err
		}
	}
	return m, nil
}

func (s *server) insertUploadedNode(ctx context.Context, tx *sql.Tx, u upload, hash string, now time.Time) (node, error) {
	var previous node
	if u.Replace != nil {
		parent := int64(0)
		if u.Parent != nil {
			parent = *u.Parent
		}
		var err error
		previous, err = s.childNode(ctx, tx, u.Owner, parent, u.Name)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && nodeID(previous) != *u.Replace) {
			return node{}, errPrecondition
		}
		if err != nil {
			return node{}, err
		}
		if u.editModified != nil && !previous.Modified.Equal(*u.editModified) {
			return node{}, errPrecondition
		}
		if err := s.retireReplacement(ctx, tx, u.Owner, *u.Replace, now, u.purgeReplaced || u.editModified != nil); err != nil {
			return node{}, err
		}
	}
	var id int64
	err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO nodes
		(uid, user_id, parent_id, name, name_fold, kind, size, mime, encrypted, enc_header, content_hash, created_at, modified_at, caption_rev, s3_etag,
		is_starred, is_archived, is_hidden)
		VALUES (?, ?, ?, ?, ?, 'file', ?, ?, ?, ?, NULLIF(?, ''), ?, ?, 1, NULLIF(?, ''), ?, ?, ?) ON CONFLICT DO NOTHING RETURNING id`),
		u.UID, u.Owner, u.Parent, u.Name, textfold.FoldName(u.Name), u.Size, u.MIME, u.Encrypted, u.Header, hash, now, u.MTime, u.S3ETag,
		previous.IsStarred, previous.IsArchived, previous.IsHidden).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return node{}, errNameConflict
	}
	if err != nil {
		return node{}, err
	}
	if u.importItem != 0 {
		// Publish the node and its import receipt atomically on job redelivery.
		var item int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE import_items SET state='completed',node_id=?,updated_at=?
 WHERE id=? AND user_id=? AND state='running' RETURNING id`), id, now, u.importItem, u.Owner).Scan(&item); err != nil {
			return node{}, err
		}
	}
	return s.activeNode(ctx, tx, u.Owner, id)
}

func uploadProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errQuota):
		problem(w, http.StatusConflict, "quota_exceeded", "User storage quota exceeded")
	case errors.Is(err, errSetupRequired):
		problem(w, http.StatusConflict, "storage_required", "Configure a storage channel for this user")
	case errors.Is(err, errKeyLocked):
		problem(w, http.StatusLocked, "key_locked", "The master key is locked")
	default:
		relocationError(w, r, err)
	}
}
