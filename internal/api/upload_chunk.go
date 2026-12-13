package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/zeebo/blake3"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/plan"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

type uploadPartStatus struct {
	No        int         `json:"no"`
	Offset    int64       `json:"offset"`
	Size      int64       `json:"size"`
	Confirmed int64       `json:"confirmed"`
	Account   *accountRef `json:"account"`
	ErrorCode string      `json:"error_code,omitempty"`
}

type accountRef struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Kind    string `json:"kind"`
	Premium bool   `json:"premium"`
}

var (
	errChangedSegment = errors.New("segment digest mismatch")
	errVaultPending   = errors.New("waiting for channel vault publication")
	errUploadReplan   = errors.New("assigned account is unavailable and this part exceeds the validated size limit")
	errUploadRestart  = errors.New("upload part was reassigned and must restart at offset zero")
	errChunkBody      = errors.New("invalid chunk length")
)

func (s *server) partAccount(ctx context.Context, owner int64, p uploadPart) (*accountRef, error) {
	if p.Account == nil {
		return nil, nil
	}
	a := &accountRef{ID: strconv.FormatInt(*p.Account, 10)}
	err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT label, kind, is_premium FROM accounts WHERE id = ? AND owner_user_id = ?"),
		*p.Account, owner).Scan(&a.Label, &a.Kind, &a.Premium)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func (s *server) completedNode(ctx context.Context, u upload) (node, error) {
	return scanNode(s.db.QueryRowContext(ctx, s.db.Rebind("SELECT "+nodeFields+" FROM nodes n WHERE n.uid = ? AND n.user_id = ?"), u.UID, u.Owner))
}

func (s *server) uploadStatus(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid upload ID")
		return
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	ctx := r.Context()
	u, err := s.uploadByID(ctx, owner, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	if u.State != "completed" && (u.State != "uploading" || !u.Expires.After(time.Now())) {
		problem(w, http.StatusNotFound, "upload_expired", "Upload expired or was cancelled")
		return
	}
	parts, err := s.uploadParts(ctx, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	ready := u.importItem == 0 && u.State == "uploading" && len(parts) > 0
	for _, p := range parts {
		ready = ready && p.Message != nil
	}
	if ready {
		release, err := s.lockUpload(ctx, id, true)
		if err != nil {
			failed(w, r, err)
			return
		}
		u, err = s.uploadByID(ctx, owner, id)
		if err == nil && u.State == "uploading" && u.Expires.After(time.Now()) {
			_, err = s.finishUpload(ctx, u)
			if err == nil {
				u.State = "completed"
			}
		}
		release()
		if err != nil {
			uploadProblem(w, r, err)
			return
		}
		if u.State != "completed" {
			problem(w, http.StatusNotFound, "upload_expired", "Upload expired or was cancelled")
			return
		}
	}
	status := make([]uploadPartStatus, 0, len(parts))
	for _, part := range parts {
		account, err := s.partAccount(ctx, owner, part)
		if err != nil {
			failed(w, r, err)
			return
		}
		entry := uploadPartStatus{No: part.No, Offset: part.Offset, Size: part.Size, Confirmed: part.confirmed(u), Account: account}
		if u.State == "uploading" && u.CopySource == nil && part.Message == nil && part.Channel != nil && !part.Sending && part.oversized() {
			route, err := s.assignedUploadRoute(ctx, owner, part)
			if err != nil {
				failed(w, r, err)
				return
			}
			if !route.eligible {
				entry.ErrorCode = "upload_replan_required"
			}
		}
		status = append(status, entry)
	}
	parent := int64(0)
	if u.Parent != nil {
		parent = *u.Parent
	}
	out := map[string]any{"state": u.State, "upload_id": strconv.FormatInt(id, 10), "name": u.Name, "size": u.Size,
		"parent_id": strconv.FormatInt(parent, 10), "chunk_size": u.chunkSize(), "parts": status}
	if u.CopySource != nil {
		out["deduplicated"] = true
		if u.State == "uploading" {
			var state string
			err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT state FROM jobs WHERE dedupe_key = ?
				ORDER BY id DESC LIMIT 1`), copyJob+":"+strconv.FormatInt(u.ID, 10)).Scan(&state)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				failed(w, r, err)
				return
			}
			if state == "dead" {
				out["error_code"] = "copy_failed"
			}
		}
	}
	if u.State == "completed" {
		n, err := s.completedNode(ctx, u)
		if err != nil {
			failed(w, r, err)
			return
		}
		out["node"] = n
	}
	respond(w, http.StatusOK, out)
}

type assignedRoute struct {
	telegram        int64
	eligible, vault bool
	paused          nullableTime
}

func (p uploadPart) oversized() bool {
	return p.Stored > int64(tg.BotMaxPieces)*tg.PieceSize || p.Pieces > tg.BotMaxPieces
}

func (s *server) assignedUploadRoute(ctx context.Context, owner int64, p uploadPart) (assignedRoute, error) {
	var route assignedRoute
	if p.Channel == nil {
		return route, nil
	}
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT c.telegram_id,c.is_vault_published,
		COALESCE(ac.is_admin AND a.enabled AND (a.kind = 'bot' OR a.is_premium)
			AND ((a.kind='user' AND a.is_premium) OR ? = FALSE), FALSE), a.paused_until
		FROM channels c LEFT JOIN account_channels ac ON ac.channel_id = c.id AND ac.account_id = ?
		LEFT JOIN accounts a ON a.id = ac.account_id AND a.owner_user_id = c.owner_user_id AND a.owner_user_id = ?
		WHERE c.id = ?`), p.oversized(), p.Account, owner, *p.Channel).Scan(&route.telegram, &route.vault, &route.eligible, &route.paused)
	return route, err
}

func (s *server) selectUploadRoute(ctx context.Context, u upload, p *uploadPart) (int64, error) {
	route, err := s.assignedUploadRoute(ctx, u.Owner, *p)
	if err != nil {
		return 0, err
	}
	if p.Sending {
		// Reconcile against the old channel before touching the assignment.
		message, err := s.findPostedPart(ctx, u, p, tg.Peer{ChannelID: route.telegram})
		if err == nil {
			ph := fmt.Sprintf("%x", blake3.Sum256(p.StoredDigests))
			return route.telegram, s.recordPostedPart(ctx, u, p, ph, message)
		}
		if !errors.Is(err, errPostedPartNotFound) {
			return 0, err
		}
	}
	if route.eligible {
		if route.paused.value != nil && route.paused.value.After(time.Now()) {
			return 0, accounts.ErrNoAccount{RetryAt: *route.paused.value}
		}
		if u.Encrypted && !route.vault {
			return 0, errVaultPending
		}
		return route.telegram, nil
	}
	class := p.Class
	switch {
	case p.oversized():
		if p.Channel != nil || p.Account != nil {
			return 0, errUploadReplan
		}
		// An older plan may have been created before getting an
		// assignment, including when its first piece drew a flood wait.
		class = plan.ClassPremium
	case class == plan.ClassPremium:
		class = plan.ClassBot
	}
	defs, err := s.settings(ctx)
	if err != nil {
		return 0, err
	}
	maxMessages := settingValue(defs, "channel-max-messages", defaultChannelMaxMessages)
	// The existing reservation, if any, is this part's own slot.
	capacityFilter := `c.active = TRUE AND c.occupied < ? + CASE WHEN c.id = ? THEN 1 ELSE 0 END`
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(channelCapacity+`SELECT DISTINCT ac.account_id,a.max_concurrent_parts
		FROM channel_capacity c JOIN account_channels ac ON ac.channel_id = c.id
		JOIN accounts a ON a.id=ac.account_id AND a.owner_user_id=c.owner_user_id AND a.enabled=TRUE AND (a.kind='bot' OR a.is_premium)
		WHERE ac.is_admin = TRUE AND (c.is_vault_published = TRUE OR ? = FALSE) AND `+capacityFilter),
		u.Owner, u.Encrypted, maxMessages, p.Channel)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	eligible := make(map[int64]bool)
	var saturated bool
	for rows.Next() {
		var account int64
		var limit int
		if err := rows.Scan(&account, &limit); err != nil {
			return 0, err
		}
		s.activeMu.Lock()
		available := s.activeParts[account] < limit
		s.activeMu.Unlock()
		eligible[account] = available
		saturated = saturated || !available
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(eligible) == 0 && u.Encrypted {
		var pendingVault bool
		if err := s.db.QueryRowContext(ctx, s.db.Rebind(channelCapacity+`SELECT EXISTS (SELECT 1 FROM channel_capacity c
			WHERE c.is_vault_published = FALSE AND `+capacityFilter+`)`),
			u.Owner, maxMessages, p.Channel).Scan(&pendingVault); err != nil {
			return 0, err
		}
		if pendingVault {
			return 0, errVaultPending
		}
	}
	reservation, err := s.router.PickEligible(ctx, class, p.Stored, eligible)
	if err != nil {
		var unavailable accounts.ErrNoAccount
		if saturated && errors.As(err, &unavailable) {
			retry := time.Now().Add(time.Second)
			if unavailable.RetryAt.IsZero() || retry.Before(unavailable.RetryAt) {
				return 0, accounts.ErrNoAccount{RetryAt: retry}
			}
		}
		return 0, err
	}
	defer reservation.Release()
	var channel, telegram int64
	// Charge the full part once it is routed. Failed or abandoned transfers
	// retain the charge because their pieces may already be on Telegram.
	fileID := p.FileID
	if p.Channel != nil || p.Account != nil {
		fileID = s.storage.NewUploadID()
	}
	err = reservation.CommitWith(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, u.Owner); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, s.db.Rebind(channelCapacity+`SELECT c.id,c.telegram_id FROM channel_capacity c
			JOIN account_channels ac ON ac.channel_id = c.id AND ac.account_id = ? AND ac.is_admin = TRUE
			JOIN accounts a ON a.id = ac.account_id AND a.owner_user_id = c.owner_user_id AND a.enabled = TRUE AND (a.kind='bot' OR a.is_premium)
			WHERE (a.paused_until IS NULL OR a.paused_until <= ?) AND (c.is_vault_published = TRUE OR ? = FALSE)
			AND `+capacityFilter+` ORDER BY c.placement_seq,c.id LIMIT 1`),
			u.Owner, reservation.Account.ID, time.Now().UTC(), u.Encrypted, maxMessages, p.Channel).Scan(&channel, &telegram)
		if errors.Is(err, sql.ErrNoRows) {
			return accounts.ErrNoAccount{RetryAt: time.Now().Add(time.Second)}
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET account_id = ?, channel_id = ?,
			tg_file_id = ?, sending = FALSE, send_floor = NULL, send_scan_next = NULL, pieces_confirmed = 0, chunk_confirmed = 0, chunk_tail = NULL
			WHERE upload_id = ? AND part_no = ?`), reservation.Account.ID, channel, fileID, u.ID, p.No)
		if err != nil {
			return err
		}
		return s.touchPlacement(ctx, tx, u.Owner, channel)
	})
	if err == nil {
		p.Account, p.Channel, p.FileID = &reservation.Account.ID, &channel, fileID
		p.Sending, p.SendFloor, p.SendScanNext = false, nil, nil
		p.ConfirmedPieces, p.ChunkConfirmed = 0, 0
	}
	return telegram, err
}

func (s *server) stageSegment(ctx context.Context, u upload, p *uploadPart, offset int64, plain, stored []byte) error {
	plainHash, storedHash := blake3.Sum256(plain), blake3.Sum256(stored)
	at := int(offset/contenthash.SegmentSize) * 32
	expectedAt := int((p.Offset+offset)/contenthash.SegmentSize) * 32
	if len(u.Expected) != 0 && !bytes.Equal(u.Expected[expectedAt:expectedAt+32], plainHash[:]) {
		return errChangedSegment
	}
	if at < len(p.PlainDigests) {
		if !bytes.Equal(p.PlainDigests[at:at+32], plainHash[:]) || !bytes.Equal(p.StoredDigests[at:at+32], storedHash[:]) {
			return errChangedSegment
		}
		return nil
	}
	if at != len(p.PlainDigests) || at != len(p.StoredDigests) {
		return errors.New("invalid upload digest state")
	}
	p.PlainDigests = append(p.PlainDigests, plainHash[:]...)
	p.StoredDigests = append(p.StoredDigests, storedHash[:]...)
	_, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE upload_parts SET plain_digests = ?, segment_digests = ? WHERE upload_id = ? AND part_no = ?"),
		p.PlainDigests, p.StoredDigests, u.ID, p.No)
	return err
}

func (s *server) sendPiece(ctx context.Context, u upload, p *uploadPart, data []byte) error {
	return s.sendPieces(ctx, u, p, [][]byte{data})
}

func (s *server) sendPieces(ctx context.Context, u upload, p *uploadPart, data [][]byte) error {
	id := *p.Account
	results := make([]error, len(data))
	var active sync.WaitGroup
	for index, piece := range data {
		active.Go(func() {
			results[index] = s.storage.SavePiece(ctx, tg.AccountID(id), p.FileID, p.ConfirmedPieces+index, p.Pieces, piece)
		})
	}
	active.Wait()
	start := p.ConfirmedPieces
	var failed error
	for _, err := range results {
		if err != nil {
			failed = err
			break
		}
		p.ConfirmedPieces++
	}

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if failed != nil {
		_ = s.router.Report(writeCtx, id, failed)
		var flood tg.FloodWait
		if p.ConfirmedPieces == 0 && errors.As(failed, &flood) {
			// Any successful out-of-order pieces belong to the old account.
			_, err := s.db.ExecContext(writeCtx, s.db.Rebind(`UPDATE upload_parts SET account_id = NULL, channel_id = NULL, tg_file_id = ?
				WHERE upload_id = ? AND part_no = ?`), s.storage.NewUploadID(), u.ID, p.No)
			if err != nil {
				return err
			}
		}
	}
	if p.ConfirmedPieces == start {
		return failed
	}
	query := s.db.Rebind("UPDATE upload_parts SET pieces_confirmed = ? WHERE upload_id = ? AND part_no = ?")
	// Imports have their own durable job. Only it can publish the node and
	// attach it to the running item in the same transaction after a restart.
	if p.ConfirmedPieces < p.Pieces || u.importItem != 0 {
		_, err := s.db.ExecContext(writeCtx, query, p.ConfirmedPieces, u.ID, p.No)
		if err != nil {
			return err
		}
		return failed
	}
	return s.db.InTx(writeCtx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(writeCtx, query, p.ConfirmedPieces, u.ID, p.No); err != nil {
			return err
		}
		_, err := s.jobs.EnqueueTx(writeCtx, tx, finalizeUploadJob, copyPayload{u.ID, u.Owner},
			jobs.Dedupe(finalizeUploadJob+":"+strconv.FormatInt(u.ID, 10)))
		return err
	})
}

func (s *server) streamPieces(ctx context.Context, u upload, p *uploadPart, start, end int64, body io.Reader, readDeadline func()) error {
	var encrypter *tgcrypto.BlockEncrypter
	streamOffset := start
	if u.Encrypted {
		key, err := s.masterKey()
		if err != nil {
			return err
		}
		encrypter, err = tgcrypto.NewBlockEncrypter(key, u.Header)
		if err != nil {
			return err
		}
		streamOffset += start / tgcrypto.BlockSize * tgcrypto.TagSize
		if p.No == 1 && start > 0 {
			streamOffset += tgcrypto.HeaderSize
		}
	}
	plain := make([]byte, min(end-start, contenthash.SegmentSize))
	carry := make([]byte, 0, tg.PieceSize)
	if u.Encrypted && start > 0 && start == p.ChunkConfirmed {
		// If no piece crossed the previous request boundary yet, join its
		// persisted ciphertext suffix to the first segment in this request.
		pending := streamOffset - int64(p.ConfirmedPieces)*tg.PieceSize
		if pending > 0 {
			if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT chunk_tail FROM upload_parts
				WHERE upload_id = ? AND part_no = ?`), u.ID, p.No).Scan(&carry); err != nil {
				return err
			}
			if pending >= tg.PieceSize || int64(len(carry)) != pending {
				return errors.New("invalid encrypted chunk checkpoint")
			}
		}
	}
	var ciphertext []byte
	if encrypter != nil {
		ciphertext = make([]byte, 0, len(plain)+len(plain)/tgcrypto.BlockSize*tgcrypto.TagSize+tgcrypto.HeaderSize+tgcrypto.TagSize)
	}
	for at := start; at < end; {
		segment := plain[:min(int64(len(plain)), end-at)]
		readDeadline()
		if _, err := io.ReadFull(body, segment); err != nil {
			if u.importItem != 0 {
				return err
			}
			return errChunkBody
		}
		stored := segment
		if encrypter != nil {
			prefix := ciphertext[:0]
			if p.No == 1 && at == 0 {
				prefix = append(prefix, u.Header...)
			}
			var err error
			stored, err = encrypter.EncryptBlocks(prefix, segment, (p.Offset+at)/tgcrypto.BlockSize, u.Size)
			if err != nil {
				return err
			}
		}
		if err := s.stageSegment(ctx, u, p, at, segment, stored); err != nil {
			return err
		}
		skip := clamp(int64(p.ConfirmedPieces)*tg.PieceSize-streamOffset-int64(len(carry)), 0, int64(len(stored)))
		streamOffset += int64(len(stored))
		stored = stored[skip:]
		if len(carry) > 0 {
			take := min(tg.PieceSize-len(carry), len(stored))
			carry = append(carry, stored[:take]...)
			stored = stored[take:]
			if len(carry) == tg.PieceSize {
				if err := s.sendPiece(ctx, u, p, carry); err != nil {
					return err
				}
				carry = carry[:0]
			}
		}
		for len(stored) >= tg.PieceSize {
			count := min(len(stored)/tg.PieceSize, 4)
			var pieces [4][]byte
			for i := range count {
				pieces[i] = stored[i*tg.PieceSize : (i+1)*tg.PieceSize]
			}
			if err := s.sendPieces(ctx, u, p, pieces[:count]); err != nil {
				return err
			}
			stored = stored[count*tg.PieceSize:]
		}
		carry = append(carry, stored...)
		at += int64(len(segment))
	}
	if end == p.Size && len(carry) > 0 {
		return s.sendPiece(ctx, u, p, carry)
	}
	if encrypter != nil && end < p.Size {
		// Acknowledge the request only after its remaining ciphertext is
		// durable. Piece progress and segment digests were persisted first.
		_, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET chunk_confirmed = ?, chunk_tail = ?
			WHERE upload_id = ? AND part_no = ?`), end, carry, u.ID, p.No)
		if err == nil {
			p.ChunkConfirmed = end
		}
		return err
	}
	return nil
}

func clamp(value, lo, hi int64) int64 { return min(max(value, lo), hi) }

func (s *server) publishPart(ctx context.Context, u upload, p *uploadPart, parts int, telegram int64, username string) error {
	if p.ConfirmedPieces != p.Pieces {
		return tg.ErrUploadIncomplete
	}
	parent := int64(0)
	if u.Parent != nil {
		parent = *u.Parent
	}
	_, prefix, err := s.ancestors(ctx, s.db, u.Owner, parent)
	if err != nil {
		return err
	}
	ph := fmt.Sprintf("%x", blake3.Sum256(p.StoredDigests))
	c, err := s.encodeUploadCaption(ctx, u, caption.Meta{Path: prefix + "/" + u.Name, User: username, ID: u.UID, Part: p.No, Parts: parts,
		Offset: p.Offset, Size: u.Size, MTime: u.MTime.Unix(), PartHash: ph, Encrypted: u.Encrypted})
	if err != nil {
		return err
	}
	ref := tg.Peer{ChannelID: telegram}
	acct := tg.AccountID(*p.Account)
	if err := s.markPartSending(ctx, u.ID, p); err != nil {
		return err
	}
	message, err := s.storage.SendDocument(ctx, acct, ref, p.FileID, p.Pieces, fmt.Sprintf("%s.p%02d", u.UID, p.No), c)
	if err != nil {
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.router.Report(dbCtx, *p.Account, err)
		if errors.Is(err, tg.ErrOutcomeUnknown) {
			return err
		}
		resetErr := s.db.InTx(dbCtx, func(tx *sql.Tx) error {
			if errors.Is(err, tg.ErrUploadIncomplete) || errors.Is(err, tg.ErrUploadExpired) {
				_, resetErr := tx.ExecContext(dbCtx, s.db.Rebind(`UPDATE upload_parts SET sending = FALSE, send_floor = NULL, send_scan_next = NULL,
					pieces_confirmed = 0, chunk_confirmed = 0, chunk_tail = NULL, tg_file_id = ? WHERE upload_id = ? AND part_no = ?`),
					s.storage.NewUploadID(), u.ID, p.No)
				return resetErr
			}
			if errors.Is(err, tg.ErrForbidden) {
				if _, grantErr := tx.ExecContext(dbCtx, s.db.Rebind(`UPDATE account_channels SET is_admin = FALSE
					WHERE channel_id = ? AND account_id = ?`), *p.Channel, *p.Account); grantErr != nil {
					return grantErr
				}
			}
			_, resetErr := tx.ExecContext(dbCtx, s.db.Rebind(`UPDATE upload_parts SET sending = FALSE, send_floor = NULL, send_scan_next = NULL
				WHERE upload_id = ? AND part_no = ?`), u.ID, p.No)
			return resetErr
		})
		return errors.Join(err, resetErr)
	}
	return s.recordPostedPart(ctx, u, p, ph, message)
}

func (s *server) recordPostedPart(ctx context.Context, u upload, p *uploadPart, ph string, message tg.Message) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	id := int64(message.Ref.MessageID)
	err := s.db.InTx(writeCtx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(writeCtx, s.db.Rebind(`UPDATE upload_parts SET message_id = ?, part_hash = ?, sending = FALSE, send_floor = NULL, send_scan_next = NULL, chunk_tail = NULL
			WHERE upload_id = ? AND part_no = ? AND message_id IS NULL`), id, ph, u.ID, p.No)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil {
			return err
		} else if count == 0 {
			return tx.QueryRowContext(writeCtx, s.db.Rebind(`SELECT message_id FROM upload_parts
				WHERE upload_id = ? AND part_no = ?`), u.ID, p.No).Scan(&id)
		}
		_, err = tx.ExecContext(writeCtx, s.db.Rebind(`UPDATE channels SET message_count = message_count + 1,
			max_message_id = CASE WHEN max_message_id < ? THEN ? ELSE max_message_id END WHERE id = ?`),
			id, id, *p.Channel)
		return err
	})
	if err == nil {
		p.Message = &id
	}
	return err
}

func (s *server) finishUpload(ctx context.Context, u upload) (*node, error) {
	parts, err := s.uploadParts(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	h := blake3.New()
	for _, part := range parts {
		if part.Message == nil {
			return nil, nil
		}
		_, _ = h.Write(part.PlainDigests)
	}
	hash := fmt.Sprintf("%x", h.Sum(nil))
	if len(parts) == 1 && parts[0].Hash != nil && *parts[0].Hash == caption.UnhashedPart {
		hash = ""
	} else if u.CopySource != nil && u.ContentHash != nil {
		hash = *u.ContentHash
	}
	var result node
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, u.Owner); err != nil {
			return err
		}
		var state string
		if err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT state FROM upload_sessions WHERE id = ?"), u.ID).Scan(&state); err != nil {
			return err
		}
		if state == "completed" {
			var err error
			result, err = scanNode(tx.QueryRowContext(ctx, s.db.Rebind("SELECT "+nodeFields+" FROM nodes n WHERE n.uid = ? AND n.user_id = ?"), u.UID, u.Owner))
			return err
		}
		if state != "uploading" {
			return sql.ErrNoRows
		}
		parent := int64(0)
		if u.Parent != nil {
			parent = *u.Parent
		}
		if _, _, err := s.ancestors(ctx, tx, u.Owner, parent); err != nil {
			return err
		}
		now := time.Now().UTC()
		r, err := s.insertUploadedNode(ctx, tx, u, hash, now)
		if err != nil {
			return err
		}
		id, _ := strconv.ParseInt(r.ID, 10, 64)
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO file_parts
			(node_id, part_no, channel_id, message_id, account_id, plain_offset, plain_size, stored_size, part_hash)
			SELECT ?, p.part_no, p.channel_id, p.message_id, a.id, p.plain_offset, p.plain_size, p.stored_size, p.part_hash
			FROM upload_parts p LEFT JOIN accounts a ON a.id = p.account_id AND a.owner_user_id = ?
			WHERE p.upload_id = ?`), id, u.Owner, u.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE upload_sessions SET state = 'completed', updated_at = ? WHERE id = ?"),
			now, u.ID); err != nil {
			return err
		}
		if _, err := s.jobs.EnqueueTx(ctx, tx, captionJob, nil, jobs.Dedupe(captionJob)); err != nil {
			return err
		}
		result, err = s.activeNode(ctx, tx, u.Owner, id)
		return err
	})
	return &result, err
}

func (s *server) putChunk(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	id, errID := strconv.ParseInt(r.PathValue("id"), 10, 64)
	no, errPart := strconv.Atoi(r.PathValue("no"))
	start, errOffset := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if errID != nil || errPart != nil || errOffset != nil || id < 1 || no < 1 || start < 0 {
		problem(w, http.StatusBadRequest, "invalid_upload_part", "Invalid upload, part or offset")
		return
	}
	ctx := r.Context()
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	body := &uploadMeter{Reader: r.Body}
	defer func() { s.recordBandwidth(ctx, owner, body.bytes, 0) }()
	partLock := &s.partLocks[(uint64(id)*31+uint64(no))%uint64(len(s.partLocks))]
	if !partLock.TryLock() {
		w.Header().Set("Retry-After", "1")
		problem(w, http.StatusTooManyRequests, "upload_busy", "Upload part is already in progress")
		return
	}
	defer partLock.Unlock()
	if err := s.acquireUploadSlot(ctx); err != nil {
		if errors.Is(err, errUploadBusy) {
			w.Header().Set("Retry-After", "1")
			problem(w, http.StatusTooManyRequests, "upload_busy", "Upload concurrency limit reached")
		} else {
			failed(w, r, err)
		}
		return
	}
	defer s.releaseUploadSlot()
	lock := &s.uploadLocks[uint64(id)%uint64(len(s.uploadLocks))]
	lock.RLock()
	defer lock.RUnlock()
	release, err := s.lockSharedUploadPart(ctx, id, no)
	if err != nil {
		failed(w, r, err)
		return
	}
	if release == nil {
		w.Header().Set("Retry-After", "1")
		problem(w, http.StatusTooManyRequests, "upload_busy", "Upload part is already in progress")
		return
	}
	defer release()
	u, err := s.uploadByID(ctx, owner, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	if u.State != "completed" && (u.State != "uploading" || !u.Expires.After(time.Now())) {
		problem(w, http.StatusNotFound, "upload_expired", "Upload expired or was cancelled")
		return
	}
	if u.importItem != 0 {
		problem(w, http.StatusConflict, "import_upload", "An import owns this upload")
		return
	}
	if u.CopySource != nil && u.State != "completed" {
		problem(w, http.StatusConflict, "copy_pending", "Telegram copy is still in progress")
		return
	}
	parts, err := s.uploadParts(ctx, id)
	if err != nil || no > len(parts) {
		if err == nil {
			err = sql.ErrNoRows
		}
		failed(w, r, err)
		return
	}
	part := &parts[no-1]
	out := map[string]any{"confirmed": part.confirmed(u), "upload_state": u.State}
	if u.State == "completed" {
		n, err := s.completedNode(ctx, u)
		if err != nil {
			failed(w, r, err)
			return
		}
		out["node"] = n
	} else {
		if part.Message == nil {
			confirmed := part.confirmed(u)
			if start != confirmed {
				respond(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "offset_mismatch",
					"message": "Upload offset changed", "details": map[string]any{"confirmed": confirmed}}})
				return
			}
			end := min(part.Size, (start/u.chunkSize()+1)*u.chunkSize())
			if r.ContentLength != end-start {
				problem(w, http.StatusBadRequest, "invalid_chunk", "Invalid chunk length")
				return
			}
			response := http.NewResponseController(w)
			defer response.SetReadDeadline(time.Time{})
			if err := s.storeChunk(ctx, u, part, len(parts), auth.Username, start, end, body, func() {
				_ = response.SetReadDeadline(time.Now().Add(time.Minute))
			}); err != nil {
				chunkError(w, r, err)
				return
			}
			out["confirmed"] = part.confirmed(u)
		}
		n, err := s.finishUpload(ctx, u)
		if err != nil {
			uploadProblem(w, r, err)
			return
		}
		if n != nil {
			out["node"], out["upload_state"] = n, "completed"
		}
	}
	account, err := s.partAccount(ctx, owner, *part)
	if err != nil {
		failed(w, r, err)
		return
	}
	out["account"] = account
	respond(w, http.StatusOK, out)
}

var errUploadBusy = errors.New("upload concurrency limit reached")

func (s *server) acquireUploadSlot(ctx context.Context) error {
	defs, err := s.settings(ctx)
	if err != nil {
		return err
	}
	limit := min(int64(cap(s.uploadWork)), settingValue(defs, "upload-concurrency", int64(3)))
	s.uploadSlots.Lock()
	defer s.uploadSlots.Unlock()
	if int64(len(s.uploadWork)) >= limit {
		return errUploadBusy
	}
	s.uploadWork <- struct{}{}
	return nil
}

func (s *server) releaseUploadSlot() { <-s.uploadWork }

func (s *server) storeChunk(ctx context.Context, u upload, part *uploadPart, count int, username string,
	start, end int64, body io.Reader, readDeadline func()) error {
	telegram, err := s.selectUploadRoute(ctx, u, part)
	if err != nil {
		return err
	}
	if part.Message != nil {
		return nil
	}
	if start != part.confirmed(u) {
		return errUploadRestart
	}
	done, err := s.admitPart(ctx, *part.Account)
	if err != nil {
		return err
	}
	defer done()
	err = s.streamPieces(ctx, u, part, start, end, body, readDeadline)
	if err != nil {
		return err
	}
	if end == part.Size {
		return s.publishPart(ctx, u, part, count, telegram, username)
	}
	return nil
}

func chunkError(w http.ResponseWriter, r *http.Request, err error) {
	var unavailable accounts.ErrNoAccount
	switch {
	case errors.As(err, &unavailable):
		if unavailable.RetryAt.After(time.Now()) {
			w.Header().Set("Retry-After", strconv.FormatInt(int64(time.Until(unavailable.RetryAt).Seconds())+1, 10))
		}
		problem(w, http.StatusTooManyRequests, "account_unavailable", "No eligible Telegram account is available")
	case errors.Is(err, errVaultPending):
		w.Header().Set("Retry-After", "2")
		problem(w, http.StatusTooManyRequests, "vault_pending", "Wait for the channel encryption vault to be pinned")
	case errors.Is(err, errUploadRestart):
		respond(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "offset_mismatch",
			"message": errUploadRestart.Error(), "details": map[string]any{"confirmed": 0}}})
	case errors.Is(err, tg.ErrOutcomeUnknown):
		w.Header().Set("Retry-After", "2")
		problem(w, http.StatusServiceUnavailable, "upload_outcome_pending", "Waiting to reconcile a Telegram post")
	case errors.Is(err, errUploadReplan):
		problem(w, http.StatusConflict, "upload_replan_required", "Cancel this upload and create a new upload with smaller parts")
	case errors.Is(err, errChangedSegment):
		problem(w, http.StatusConflict, "segment_mismatch", "The resent bytes differ from the original segment")
	case errors.Is(err, errChunkBody):
		problem(w, http.StatusBadRequest, "invalid_chunk", "Invalid chunk length")
	case errors.Is(err, errKeyLocked), errors.Is(err, sql.ErrNoRows):
		uploadProblem(w, r, err)
	default:
		telegramProblem(w, err)
	}
}

// Upload chunks and worker sends share the same per-account admission
// counters. An idle resumable part holds its channel placement but no slot.
func (s *server) admitPart(ctx context.Context, account int64) (func(), error) {
	var limit int
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT max_concurrent_parts FROM accounts WHERE id = ? AND enabled=TRUE"),
		account).Scan(&limit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, accounts.ErrNoAccount{}
		}
		return nil, err
	}
	release, err := s.lockAccountPart(ctx, account, limit)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, accounts.ErrNoAccount{RetryAt: time.Now().Add(time.Second)}
	}
	s.activeMu.Lock()
	if s.activeParts[account] >= limit {
		s.activeMu.Unlock()
		release()
		return nil, accounts.ErrNoAccount{RetryAt: time.Now().Add(time.Second)}
	}
	s.activeParts[account]++
	s.activeMu.Unlock()
	return func() {
		release()
		s.activeMu.Lock()
		if s.activeParts[account] <= 1 {
			delete(s.activeParts, account)
		} else {
			s.activeParts[account]--
		}
		s.activeMu.Unlock()
	}, nil
}
