package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const copyJob = "copy_file"

var (
	errCopyUnavailable = errors.New("no Telegram account can reach both channels")
	errCopyPending     = errors.New("Telegram copy is queued for retry")
	errCopySourceGone  = errors.New("copy source is missing")
	errCopyTargetGone  = errors.New("copy destination is missing")
)

type copyPart struct {
	no                         int
	offset, size, stored       int64
	channel, telegram, account int64
	source                     tg.MessageRef
	hash, kind                 string
}

func (s *server) copyRoutes(ctx context.Context, tx *sql.Tx, source, owner, limit int64, only int, reuse *int64, includePaused bool) ([]copyPart, error) {
	// Prefer a bot with rights in both channels. Reserve space for all parts
	// together while holding the owner's tree lock.
	rows, err := tx.QueryContext(ctx, s.db.Rebind(channelCapacity+`SELECT p.part_no,p.plain_offset,p.plain_size,p.stored_size,
		p.part_hash,src.telegram_id,p.message_id,dst.id,dst.telegram_id,a.id,
		dst.occupied - CASE WHEN dst.id = ? THEN 1 ELSE 0 END, a.kind
		FROM file_parts p JOIN channels src ON src.id = p.channel_id
		JOIN account_channels access ON access.channel_id = src.id AND access.is_admin = TRUE
		JOIN accounts a ON a.id = access.account_id AND a.owner_user_id = src.owner_user_id AND a.enabled = TRUE AND (a.kind='bot' OR a.is_premium)
		JOIN account_channels dest ON dest.account_id = a.id AND dest.is_admin = TRUE
		JOIN channel_capacity dst ON dst.id = dest.channel_id AND dst.owner_user_id = a.owner_user_id AND (dst.active = TRUE OR dst.id = ?)
			AND dst.occupied < ? + CASE WHEN dst.id = ? THEN 1 ELSE 0 END
		JOIN nodes n ON n.id = p.node_id AND n.user_id = src.owner_user_id AND (n.encrypted = FALSE OR dst.is_vault_published = TRUE)
		WHERE p.node_id = ? AND (? = 0 OR p.part_no = ?) AND (a.paused_until IS NULL OR a.paused_until <= ? OR ?)
		ORDER BY p.part_no, CASE WHEN a.kind = 'bot' THEN 0 ELSE 1 END, dst.placement_seq, dst.id, a.id`),
		owner, reuse, reuse, limit, reuse, source, only, only, time.Now().UTC(), includePaused)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups [][]copyPart
	available := make(map[int64]int64)
	last := 0
	for rows.Next() {
		var part copyPart
		var occupied int64
		if err := rows.Scan(&part.no, &part.offset, &part.size, &part.stored, &part.hash, &part.source.Channel, &part.source.MessageID,
			&part.channel, &part.telegram, &part.account, &occupied, &part.kind); err != nil {
			return nil, err
		}
		if part.no != last {
			groups = append(groups, nil)
			last = part.no
		}
		available[part.channel] = limit - occupied
		groups[len(groups)-1] = append(groups[len(groups)-1], part)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	pending, err := s.pendingParts(ctx, tx, owner)
	if err != nil {
		return nil, err
	}
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	routes := placeCopyParts(groups, available, pending, s.copyTurn)
	for _, route := range routes {
		if s.copyTurn == nil {
			s.copyTurn = make(map[int64]uint64)
		}
		s.copyTurns++
		s.copyTurn[route.account] = s.copyTurns
	}
	return routes, nil
}

// pendingParts counts the parts each of the owner's accounts still has to post.
func (s *server) pendingParts(ctx context.Context, tx *sql.Tx, owner int64) (map[int64]int, error) {
	rows, err := tx.QueryContext(ctx, s.db.Rebind(`SELECT p.account_id, COUNT(*) FROM upload_sessions u
		JOIN upload_parts p ON p.upload_id = u.id
		WHERE u.user_id = ? AND u.state = 'uploading' AND p.message_id IS NULL AND p.account_id IS NOT NULL
		GROUP BY p.account_id`), owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := make(map[int64]int)
	for rows.Next() {
		var account int64
		var count int
		if err := rows.Scan(&account, &count); err != nil {
			return nil, err
		}
		pending[account] = count
	}
	return pending, rows.Err()
}

// Try free slots in routing order first. When an earlier part holds the
// only slot the current part can use, move that earlier part along an
// alternate route. Each visited channel is checked once per search.
//
// Accounts that serve the same channel take turns: the one with the fewest
// pending parts first, then the one whose last copy (in turn) is longest ago.
func placeCopyParts(groups [][]copyPart, available map[int64]int64, pending map[int64]int, turn map[int64]uint64) []copyPart {
	result := make([]copyPart, len(groups))
	occupants := make(map[int64][]int)
	lastPick := make(map[int64]int)
	sequence := 0
	choose := func(index int, route copyPart) {
		sequence++
		lastPick[route.channel] = sequence
		if previous := result[index]; previous.no != 0 {
			pending[previous.account]--
		}
		pending[route.account]++
		result[index] = route
	}
	better := func(a, b copyPart) bool {
		if a.kind != b.kind {
			return false // routes list the preferred kind first
		}
		if a.channel != b.channel {
			return lastPick[a.channel] < lastPick[b.channel]
		}
		return cmp.Or(cmp.Compare(pending[a.account], pending[b.account]), cmp.Compare(turn[a.account], turn[b.account])) < 0
	}
	var place func(int, map[int64]bool) bool
	place = func(index int, visited map[int64]bool) bool {
		var chosen copyPart
		for _, route := range groups[index] {
			if visited[route.channel] || int64(len(occupants[route.channel])) >= available[route.channel] {
				continue
			}
			if chosen.no == 0 || better(route, chosen) {
				chosen = route
			}
		}
		if chosen.no != 0 {
			occupants[chosen.channel] = append(occupants[chosen.channel], index)
			choose(index, chosen)
			return true
		}
		for _, route := range groups[index] {
			if visited[route.channel] {
				continue
			}
			visited[route.channel] = true
			for i, other := range occupants[route.channel] {
				if place(other, visited) {
					occupants[route.channel][i] = index
					choose(index, route)
					return true
				}
			}
		}
		return false
	}
	for index := range groups {
		if !place(index, make(map[int64]bool)) {
			return nil
		}
	}
	return result
}

// Find matching files owned by the uploader. A candidate can still fail
// routing for some parts.
func (s *server) dedupSources(ctx context.Context, tx *sql.Tx, u upload, hash string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, s.db.Rebind(`SELECT n.id FROM nodes n WHERE n.content_hash = ?
		AND n.kind = 'file' AND n.size = ? AND n.encrypted = ? AND n.trashed_at IS NULL
		AND n.user_id = ? ORDER BY n.id`), hash, u.Size, u.Encrypted, u.Owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		sources = append(sources, id)
	}
	return sources, rows.Err()
}

type copySource struct {
	size       int64
	header     []byte
	hash       *string
	mime, etag string
	encrypted  bool
}

func (s *server) planCopy(ctx context.Context, tx *sql.Tx, source, owner, limit int64, includePaused bool) (copySource, []copyPart, error) {
	var meta copySource
	var count int
	query := `SELECT size,enc_header,content_hash,COALESCE(mime,''),COALESCE(s3_etag,''),
		encrypted,(SELECT COUNT(*) FROM file_parts WHERE node_id = n.id)
		FROM nodes n WHERE id = ? AND user_id = ? AND kind = 'file' AND trashed_at IS NULL`
	if s.db.Dialect == db.Postgres {
		query += " FOR SHARE"
	}
	err := tx.QueryRowContext(ctx, s.db.Rebind(query), source, owner).
		Scan(&meta.size, &meta.header, &meta.hash, &meta.mime, &meta.etag, &meta.encrypted, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return meta, nil, errCopyUnavailable
	}
	if err != nil {
		return meta, nil, err
	}
	routes, err := s.copyRoutes(ctx, tx, source, owner, limit, 0, nil, includePaused)
	if err != nil {
		return meta, nil, err
	}
	if len(routes) != count || (meta.size > 0 && count == 0) {
		return meta, nil, errCopyUnavailable
	}
	return meta, routes, nil
}

func (s *server) beginCopy(ctx context.Context, tx *sql.Tx, source int64, u *upload, now time.Time, limit int64) (bool, error) {
	meta, routes, err := s.planCopy(ctx, tx, source, u.Owner, limit, false)
	if errors.Is(err, errCopyUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	u.Size, u.Header, u.MIME, u.Encrypted = meta.size, meta.header, meta.mime, meta.encrypted
	u.ContentHash, u.CopySource, u.S3ETag = meta.hash, &source, meta.etag
	err = tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO upload_sessions
		(uid,user_id,parent_id,name,size,mime,content_hash,encrypted,enc_header,mtime,state,created_at,updated_at,expires_at,copy_source_id,replace_node_id,purge_replaced,s3_etag)
		VALUES (?,?,?,?,?,?,?,?,?,?,'uploading',?,?,?,?,?,?,NULLIF(?, '')) RETURNING id`),
		u.UID, u.Owner, u.Parent, u.Name, u.Size, u.MIME, u.ContentHash, u.Encrypted, u.Header, u.MTime, now, now, u.Expires, source, u.Replace, u.purgeReplaced, u.S3ETag).Scan(&u.ID)
	if err != nil {
		return false, err
	}
	if err := s.reserveCopyParts(ctx, tx, *u, routes); err != nil {
		return false, err
	}
	_, err = s.jobs.EnqueueTx(ctx, tx, copyJob, copyPayload{u.ID, u.Owner}, jobs.Dedupe(copyJob+":"+strconv.FormatInt(u.ID, 10)))
	return err == nil, err
}

func (s *server) reserveCopyParts(ctx context.Context, tx *sql.Tx, u upload, routes []copyPart) error {
	for _, route := range routes {
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO upload_parts
			(upload_id,part_no,tg_file_id,pieces_total,plain_offset,plain_size,stored_size,account_id,channel_id,part_hash)
			VALUES (?,?,?,0,?,?,?,?,?,?)`), u.ID, route.no, s.storage.NewUploadID(), route.offset, route.size, route.stored, route.account, route.channel, route.hash); err != nil {
			return err
		}
		if err := s.touchPlacement(ctx, tx, u.Owner, route.channel); err != nil {
			return err
		}
	}
	return nil
}

type copyPayload struct{ Upload, Owner int64 }

func (s *server) runCopy(ctx context.Context, job *jobs.Job) error {
	var payload copyPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return jobs.Permanent{Cause: err}
	}
	release, err := s.lockUpload(ctx, payload.Upload, false)
	if err != nil {
		return err
	}
	if release == nil {
		return uploadLocked()
	}
	defer release()
	u, err := s.uploadByID(ctx, payload.Owner, payload.Upload)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (u.State != "uploading" || u.CopySource == nil || !u.Expires.After(time.Now()))) {
		return nil
	}
	if err != nil {
		return err
	}
	err = s.attemptCopy(ctx, &u)
	if ctx.Err() == nil && job.Dies(err) {
		// Nothing will finish this copy. Give its name and quota back now
		// instead of when the session expires.
		if cancelErr := s.cancelUploadLocked(ctx, u.Owner, u.ID); cancelErr != nil {
			// Not permanent, so that another run can cancel it.
			return fmt.Errorf("cancel a copy that failed (%v): %w", err, cancelErr)
		}
	}
	return err
}

// attemptCopy runs under the upload lock. Its error is the job's outcome.
func (s *server) attemptCopy(ctx context.Context, u *upload) error {
	failedSources := make(map[int64]bool)
	for {
		_, err := s.copyUpload(ctx, *u)
		switch {
		case errors.Is(err, errCopyTargetGone):
			return jobs.Permanent{Cause: err}
		case errors.Is(err, errCopySourceGone):
			failedSources[*u.CopySource] = true
			if replaceErr := s.replaceCopySource(ctx, u, failedSources); replaceErr != nil {
				if errors.Is(replaceErr, errCopyUnavailable) {
					return jobs.Permanent{Cause: err}
				}
				return retryAccountJob(replaceErr)
			}
		case errors.Is(err, errCopyUnavailable), errors.Is(err, errVaultPending):
			return jobs.RetryAfter{At: time.Now().Add(accounts.ReservationRetry), Cause: err}
		default:
			return retryAccountJob(err)
		}
	}
}

// replaceCopySource runs under the upload lock. Different sources can have
// different part boundaries and encryption headers. Switch the source,
// replace all reservations, and queue cleanup of old posts atomically.
func (s *server) replaceCopySource(ctx context.Context, u *upload, failedSources map[int64]bool) error {
	if u.ContentHash == nil {
		return errCopyUnavailable
	}
	var selected int64
	var header []byte
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, u.Owner); err != nil {
			return err
		}
		defs, err := s.settingsFrom(ctx, tx)
		if err != nil {
			return err
		}
		limit := settingValue(defs, "channel-max-messages", defaultChannelMaxMessages)
		sources, err := s.dedupSources(ctx, tx, *u, *u.ContentHash)
		if err != nil {
			return err
		}
		// Release the old reservations before planning so their capacity
		// is available to the replacement. Roll back if none can be used.
		now := time.Now().UTC()
		if err := s.resetCopyParts(ctx, tx, *u, now); err != nil {
			return err
		}
		// Prefer a route available now. A paused account can still hold a
		// reservation, and selectCopyRoute will retry after its pause.
		for _, includePaused := range []bool{false, true} {
			for _, source := range sources {
				if failedSources[source] {
					continue
				}
				meta, routes, err := s.planCopy(ctx, tx, source, u.Owner, limit, includePaused)
				if errors.Is(err, errCopyUnavailable) {
					continue
				}
				if err != nil {
					return err
				}
				if err := s.reserveCopyParts(ctx, tx, *u, routes); err != nil {
					return err
				}
				selected, header = source, meta.header
				_, err = tx.ExecContext(ctx, s.db.Rebind(`UPDATE upload_sessions SET copy_source_id = ?, enc_header = ?, updated_at = ?
					WHERE id = ?`), selected, header, now, u.ID)
				return err
			}
		}
		return errCopyUnavailable
	})
	if err == nil {
		u.CopySource, u.Header = &selected, header
	}
	return err
}

func (s *server) resetCopyParts(ctx context.Context, tx *sql.Tx, u upload, now time.Time) error {
	var posted, uncertain bool
	if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT
		EXISTS (SELECT 1 FROM upload_parts WHERE upload_id = ? AND message_id IS NOT NULL),
		EXISTS (SELECT 1 FROM upload_parts WHERE upload_id = ? AND message_id IS NULL AND sending = TRUE)`),
		u.ID, u.ID).Scan(&posted, &uncertain); err != nil {
		return err
	}
	if uncertain {
		return tg.ErrOutcomeUnknown
	}
	if posted {
		// The expiry worker can delete these posts by their recorded IDs.
		// Its cancelled session keeps the channel references until cleanup.
		var uid [16]byte
		rand.Read(uid[:])
		var cleanupID int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO upload_sessions
			(uid,user_id,name,size,state,created_at,updated_at,expires_at)
			VALUES (?,?,?,0,'cancelled',?,?,?) RETURNING id`),
			hex.EncodeToString(uid[:]), u.Owner, u.Name, now, now, now).Scan(&cleanupID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET upload_id = ?
			WHERE upload_id = ? AND message_id IS NOT NULL`), cleanupID, u.ID); err != nil {
			return err
		}
		if _, err := s.jobs.EnqueueTx(ctx, tx, expiredUploadJob, nil, jobs.Dedupe(expiredUploadJob)); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM upload_parts WHERE upload_id = ?"), u.ID)
	return err
}

func (s *server) copyUpload(ctx context.Context, u upload) (*node, error) {
	parts, err := s.uploadParts(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	parent := int64(0)
	if u.Parent != nil {
		parent = *u.Parent
	}
	_, path, err := s.ancestors(ctx, s.db, u.Owner, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.Join(errCopyTargetGone, err)
	}
	if err != nil {
		return nil, err
	}
	var username string
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT username FROM users WHERE id = ?"), u.Owner).Scan(&username); err != nil {
		return nil, err
	}
	for _, p := range parts {
		if p.Message != nil {
			continue
		}
		if p.Channel == nil || p.Hash == nil {
			return nil, errCopyUnavailable
		}
		ph := *p.Hash
		var msg tg.Message
		if p.Sending {
			var telegram int64
			err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT telegram_id FROM channels WHERE id = ?"), *p.Channel).Scan(&telegram)
			if err != nil {
				return nil, err
			}
			msg, err = s.findPostedPart(ctx, u, &p, tg.Peer{ChannelID: telegram})
			if err == nil {
				if err := s.recordPostedPart(ctx, u, &p, ph, msg); err != nil {
					return nil, err
				}
				continue
			}
			if !errors.Is(err, errPostedPartNotFound) {
				return nil, err
			}
			if _, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts
				SET sending=FALSE,send_floor=NULL,send_scan_next=NULL WHERE upload_id=? AND part_no=?`), u.ID, p.No); err != nil {
				return nil, err
			}
			p.Sending = false
			p.SendFloor = nil
			p.SendScanNext = nil
		}
		source, dst, err := s.selectCopyRoute(ctx, u, &p)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errors.Join(errCopySourceGone, err)
			}
			return nil, err
		}
		acct := tg.AccountID(*p.Account)
		meta := caption.Meta{Path: path + "/" + u.Name, User: username, ID: u.UID, Part: p.No, Parts: len(parts), Offset: p.Offset,
			Size: u.Size, MTime: u.MTime.Unix(), PartHash: ph, Encrypted: u.Encrypted}
		if u.ContentHash != nil {
			meta.ContentHash = *u.ContentHash
		}
		meta, err = s.uploadCaptionMeta(ctx, u, meta)
		if err != nil {
			return nil, err
		}
		text, digest, err := s.encodeCaptionDigest(ctx, meta)
		if err != nil {
			return nil, err
		}
		done, err := s.admitPart(ctx, *p.Account)
		if err != nil {
			return nil, err
		}
		if err := s.markPartSendingCaption(ctx, u.ID, &p, digest); err != nil {
			done()
			return nil, err
		}
		if storage, ok := s.storage.(interface {
			CopyDocumentWithID(context.Context, tg.AccountID, tg.MessageRef, tg.Peer, string, int64) (tg.Message, error)
		}); ok {
			msg, err = storage.CopyDocumentWithID(ctx, acct, source, dst, text, p.FileID)
		} else {
			msg, err = s.storage.CopyDocument(ctx, acct, source, dst, text)
		}
		done()
		if err != nil {
			dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			reportErr := s.router.Report(dbCtx, *p.Account, err)
			var resetErr error
			if !errors.Is(err, tg.ErrOutcomeUnknown) {
				resetErr = s.db.InTx(dbCtx, func(tx *sql.Tx) error {
					if errors.Is(err, tg.ErrForbidden) {
						channel := dst.ChannelID
						var rejected tg.ChannelError
						if errors.As(err, &rejected) {
							channel = rejected.ChannelID
						}
						if _, err := tx.ExecContext(dbCtx, s.db.Rebind(`UPDATE account_channels SET is_admin=FALSE
							WHERE account_id=? AND channel_id=(SELECT id FROM channels WHERE telegram_id=? AND owner_user_id=?)`),
							*p.Account, channel, u.Owner); err != nil {
							return err
						}
					}
					_, err := tx.ExecContext(dbCtx, s.db.Rebind(`UPDATE upload_parts
						SET sending=FALSE,send_floor=NULL,send_scan_next=NULL WHERE upload_id=? AND part_no=?`), u.ID, p.No)
					return err
				})
			}
			cancel()
			var channelErr tg.ChannelError
			if resetErr == nil && !errors.Is(err, tg.ErrOutcomeUnknown) && errors.Is(err, tg.ErrNotFound) &&
				(!errors.As(err, &channelErr) || channelErr.ChannelID == source.Channel) {
				err = errors.Join(errCopySourceGone, err)
			}
			return nil, errors.Join(err, reportErr, resetErr)
		}
		if err := s.recordPostedPart(ctx, u, &p, ph, msg); err != nil {
			return nil, err
		}
	}
	return s.finishUpload(ctx, u)
}

// selectCopyRoute keeps an eligible reservation. A lost route, or one on a
// paused account, is replaced by another one that is available now, but only
// after the outcome of an earlier send is known. Without a replacement a paused
// account is waited for.
func (s *server) selectCopyRoute(ctx context.Context, u upload, p *uploadPart) (tg.MessageRef, tg.Peer, error) {
	var src tg.MessageRef
	var dst tg.Peer
	var eligible, vault bool
	var paused nullableTime
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT source.telegram_id,sp.message_id,dest.telegram_id,dest.is_vault_published,
		COALESCE(a.enabled AND (a.kind='bot' OR a.is_premium) AND src_grant.is_admin AND dst_grant.is_admin, FALSE), a.paused_until
		FROM file_parts sp JOIN nodes n ON n.id=sp.node_id
		JOIN channels source ON source.id=sp.channel_id AND source.owner_user_id=n.user_id
		JOIN channels dest ON dest.id=?
		LEFT JOIN accounts a ON a.id=? AND a.owner_user_id=n.user_id AND a.owner_user_id=dest.owner_user_id
		LEFT JOIN account_channels src_grant ON src_grant.account_id=a.id AND src_grant.channel_id=source.id
		LEFT JOIN account_channels dst_grant ON dst_grant.account_id=a.id AND dst_grant.channel_id=dest.id
		WHERE sp.node_id=? AND sp.part_no=? AND n.user_id=?`), *p.Channel, p.Account, *u.CopySource, p.No, u.Owner).
		Scan(&src.Channel, &src.MessageID, &dst.ChannelID, &vault, &eligible, &paused)
	if err != nil {
		return src, dst, err
	}
	waiting := eligible && paused.value != nil && paused.value.After(time.Now())
	if waiting && p.Sending {
		return src, dst, accounts.ErrNoAccount{RetryAt: *paused.value}
	}
	if eligible && !waiting {
		if u.Encrypted && !vault {
			return src, dst, errVaultPending
		}
		return src, dst, nil
	}
	var replacement copyPart
	fileID := s.storage.NewUploadID()
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, u.Owner); err != nil {
			return err
		}
		defs, err := s.settingsFrom(ctx, tx)
		if err != nil {
			return err
		}
		limit := settingValue(defs, "channel-max-messages", defaultChannelMaxMessages)
		routes, err := s.copyRoutes(ctx, tx, *u.CopySource, u.Owner, limit, p.No, p.Channel, false)
		if err != nil {
			return err
		}
		if len(routes) == 0 {
			return errCopyUnavailable
		}
		replacement = routes[0]
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET account_id=?,channel_id=?,
			tg_file_id=?,sending=FALSE,send_floor=NULL,send_scan_next=NULL WHERE upload_id=? AND part_no=?`),
			replacement.account, replacement.channel, fileID, u.ID, p.No); err != nil {
			return err
		}
		return s.touchPlacement(ctx, tx, u.Owner, replacement.channel)
	})
	if waiting && errors.Is(err, errCopyUnavailable) {
		err = accounts.ErrNoAccount{RetryAt: *paused.value}
	}
	if err != nil {
		return src, dst, err
	}
	p.Account, p.Channel, p.FileID = &replacement.account, &replacement.channel, fileID
	p.Sending, p.SendFloor, p.SendScanNext = false, nil, nil
	return replacement.source, tg.Peer{ChannelID: replacement.telegram}, nil
}

func (s *server) copyInRequest(w http.ResponseWriter, r *http.Request, u upload) {
	result, err := s.completeCopy(r.Context(), u)
	if err == nil && result != nil {
		respond(w, http.StatusOK, map[string]any{"status": "completed", "node": result, "deduplicated": true})
		return
	}
	respond(w, http.StatusAccepted, map[string]any{"status": "copy_pending", "deduplicated": true,
		"upload_id": strconv.FormatInt(u.ID, 10), "expires_at": u.Expires})
}

func (s *server) copyNodes(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	var body struct {
		IDs      []string `json:"ids"`
		Target   string   `json:"target_id"`
		Conflict string   `json:"conflict"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !validConflict(body.Conflict, true) {
		problem(w, http.StatusBadRequest, "invalid_request", "Invalid conflict policy")
		return
	}
	dest, err := strconv.ParseInt(body.Target, 10, 64)
	if err != nil || dest < 0 || len(body.IDs) == 0 || len(body.IDs) > 500 {
		problem(w, http.StatusBadRequest, "invalid_copy", "Invalid selection or destination")
		return
	}
	ids, ok := parseNodeIDs(w, body.IDs)
	if !ok {
		return
	}
	ctx := r.Context()
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	result := preparedCopies{top: []node{}}
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		return s.prepareCopies(ctx, tx, owner, dest, ids, copyOptions{conflict: body.Conflict}, &result)
	})
	if errors.Is(err, errCopyUnavailable) {
		problem(w, http.StatusConflict, "copy_unavailable", "No Telegram account can access both storage channels")
		return
	}
	if err != nil {
		uploadProblem(w, r, err)
		return
	}
	for _, queued := range result.pending {
		if !queued.top {
			continue
		}
		n, err := s.completeCopy(ctx, queued.upload)
		if err != nil {
			problem(w, http.StatusServiceUnavailable, "copy_pending", "Telegram copy is queued for retry")
			return
		}
		if n != nil {
			result.top = append(result.top, *n)
		}
	}
	respond(w, http.StatusOK, batchResult{Nodes: result.top, Skipped: result.skipped})
}

type copyOptions struct {
	conflict string
	name     string
	replace  *int64 // existing file, replaced at commit
	shallow  bool
}

type queuedCopy struct {
	upload upload
	top    bool
}

type preparedCopies struct {
	skipped []string
	top     []node
	pending []queuedCopy
}

// prepareCopies runs under the owner's tree lock. The worker and protocol
// adapters share the same durable copy sessions and Telegram document IDs.
func (s *server) prepareCopies(ctx context.Context, tx *sql.Tx, owner, dest int64, ids []int64, options copyOptions, result *preparedCopies) error {
	type original struct {
		node
		oldParent int64
		id        int64
	}
	defs, err := s.settingsFrom(ctx, tx)
	if err != nil {
		return err
	}
	limit := settingValue(defs, "channel-max-messages", defaultChannelMaxMessages)
	now := time.Now().UTC()
	parents, prefix, err := s.ancestors(ctx, tx, owner, dest)
	if err != nil {
		return err
	}
	quota, used, err := s.uploadQuota(ctx, tx, owner, now)
	if err != nil {
		return err
	}
	for _, root := range ids {
		for _, entry := range parents {
			if entry.ID == strconv.FormatInt(root, 10) {
				return errCycle
			}
		}
		rootNode, err := s.activeNode(ctx, tx, owner, root)
		if err != nil {
			return err
		}
		sourceParent, _ := strconv.ParseInt(*rootNode.Parent, 10, 64)
		if _, _, err := s.ancestors(ctx, tx, owner, sourceParent); err != nil {
			return err
		}
		if options.name != "" {
			rootNode.Name = options.name
		}
		replace := options.replace
		if options.conflict != "" && options.conflict != "fail" {
			rootNode.Name, replace, err = s.resolveConflict(ctx, tx, owner, dest, rootNode, options.conflict)
			if errors.Is(err, errSkipConflict) {
				result.skipped = append(result.skipped, rootNode.ID)
				continue
			}
			if err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, s.db.Rebind(subtree+`SELECT `+s.nodeFields()+`
			FROM nodes n JOIN subtree st ON st.id = n.id WHERE n.trashed_at IS NULL ORDER BY LENGTH(st.suffix), st.suffix`),
			root, owner, owner)
		if err != nil {
			return err
		}
		var originals []original
		for rows.Next() {
			n, err := scanNode(rows)
			if err != nil {
				rows.Close()
				return err
			}
			id, _ := strconv.ParseInt(n.ID, 10, 64)
			oldParent, _ := strconv.ParseInt(*n.Parent, 10, 64)
			if id == root {
				n.Name = rootNode.Name
			} else if options.shallow {
				continue
			}
			originals = append(originals, original{node: n, id: id, oldParent: oldParent})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		copied := make(map[int64]int64)
		suffixes := make(map[int64]string)
		for _, entry := range originals {
			parent, ok := copied[entry.oldParent]
			if entry.id == root {
				parent, ok = dest, true
			}
			if !ok {
				continue
			}
			suffix := suffixes[entry.oldParent] + "/" + entry.Name
			if err := caption.ValidateStoredPath(prefix + suffix); err != nil {
				return err
			}
			suffixes[entry.id] = suffix
			var target *int64
			if parent != 0 {
				target = &parent
			}
			var uid [16]byte
			rand.Read(uid[:])
			u := upload{UID: hex.EncodeToString(uid[:]), Owner: owner, Parent: target, Name: entry.Name, Size: entry.Size,
				MTime: entry.Modified, Expires: now.Add(uploadTTL), State: "uploading"}
			if entry.id == root {
				u.Replace = replace
				u.purgeReplaced = replace != nil && options.conflict == "replace"
			}
			if err := s.reserveUploadName(ctx, tx, u, parent); err != nil {
				return err
			}
			if entry.Kind == "dir" {
				var id int64
				if err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO nodes (uid,user_id,parent_id,name,name_fold,kind,created_at,modified_at)
					VALUES (?,?,?,?,?,'dir',?,?) RETURNING id`), u.UID, owner, target, u.Name, textfold.FoldName(u.Name), now, u.MTime).Scan(&id); err != nil {
					return err
				}
				copied[entry.id] = id
				if entry.id == root {
					n, err := s.activeNode(ctx, tx, owner, id)
					if err != nil {
						return err
					}
					result.top = append(result.top, n)
				}
				continue
			}
			if quota != nil && entry.Size > *quota-used {
				return errQuota
			}
			used += entry.Size
			ok, err = s.beginCopy(ctx, tx, entry.id, &u, now, limit)
			if err != nil {
				return err
			}
			if !ok {
				return s.noCopyRoute(ctx, tx, entry.id, owner, limit)
			}
			result.pending = append(result.pending, queuedCopy{upload: u, top: entry.id == root})
		}
	}
	return nil
}

// noCopyRoute explains why a file cannot be copied now. A client may repeat its
// request after a pause, but must give up if no account reaches both channels.
func (s *server) noCopyRoute(ctx context.Context, tx *sql.Tx, source, owner, limit int64) error {
	if _, _, err := s.planCopy(ctx, tx, source, owner, limit, true); err != nil {
		return err
	}
	until := time.Now().UTC()
	err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT a.paused_until FROM file_parts p
		JOIN account_channels ac ON ac.channel_id = p.channel_id AND ac.is_admin = TRUE
		JOIN accounts a ON a.id = ac.account_id AND a.owner_user_id = ? AND a.enabled = TRUE AND (a.kind = 'bot' OR a.is_premium = TRUE)
		WHERE p.node_id = ? AND a.paused_until > ? ORDER BY a.paused_until LIMIT 1`), owner, source, until).Scan(&until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return accounts.ErrNoAccount{RetryAt: until}
}

// dropCopy cancels a copy that has not reached Telegram yet, so that a client
// which gets an error can send its request again. It leaves alone a copy that
// a worker has taken over, and one with a posted or uncertain part.
func (s *server) dropCopy(ctx context.Context, u upload) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	release, err := s.lockUpload(ctx, u.ID, false)
	if err != nil || release == nil {
		return err
	}
	defer release()
	current, err := s.uploadByID(ctx, u.Owner, u.ID)
	if err != nil || current.State != "uploading" {
		return err
	}
	parts, err := s.uploadParts(ctx, u.ID)
	if err != nil || slices.ContainsFunc(parts, func(p uploadPart) bool { return p.Sending || p.Message != nil }) {
		return err
	}
	return s.cancelUploadLocked(ctx, u.Owner, u.ID)
}

func (s *server) completeCopy(ctx context.Context, u upload) (*node, error) {
	release, err := s.lockUpload(ctx, u.ID, true)
	if err != nil {
		return nil, err
	}
	defer release()
	current, err := s.uploadByID(ctx, u.Owner, u.ID)
	if err != nil {
		return nil, err
	}
	if current.State == "completed" {
		n, err := s.completedNode(ctx, current)
		return &n, err
	}
	if current.State != "uploading" || !current.Expires.After(time.Now()) {
		return nil, sql.ErrNoRows
	}
	return s.copyUpload(ctx, current)
}
