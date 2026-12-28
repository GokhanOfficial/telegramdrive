package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/zeebo/blake3"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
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
	errPipeAborted    = errors.New("upload pipeline aborted")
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
	return scanNode(s.db.QueryRowContext(ctx, s.db.Rebind("SELECT "+s.nodeFields()+" FROM nodes n WHERE n.uid = ? AND n.user_id = ?"), u.UID, u.Owner))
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
	if errors.Is(err, sql.ErrNoRows) || err == nil && u.State == "cancelled" {
		// A copy that used up its retries is cancelled and soon deleted. Its
		// job still tells the client why.
		gaveUp, jobErr := s.copyGaveUp(ctx, owner, id)
		if jobErr != nil {
			failed(w, r, jobErr)
			return
		}
		if gaveUp {
			respond(w, http.StatusOK, map[string]any{"state": "cancelled", "upload_id": strconv.FormatInt(id, 10),
				"deduplicated": true, "error_code": "copy_failed", "parts": []uploadPartStatus{}})
			return
		}
	}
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

// copyGaveUp reports whether the last job of owner's copy session id is dead.
// The session itself may be gone: IDs are never reused.
func (s *server) copyGaveUp(ctx context.Context, owner, id int64) (bool, error) {
	var state, raw string
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT state, payload_json FROM jobs WHERE dedupe_key = ?
		ORDER BY id DESC LIMIT 1`), copyJob+":"+strconv.FormatInt(id, 10)).Scan(&state, &raw)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state != "dead" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var payload copyPayload
	return json.Unmarshal([]byte(raw), &payload) == nil && payload.Owner == owner, nil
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
	available := make(map[int64]int) // accounts with room, by parts in progress
	var found, saturated bool
	for rows.Next() {
		var account int64
		var limit int
		if err := rows.Scan(&account, &limit); err != nil {
			return 0, err
		}
		s.activeMu.Lock()
		active := s.activeParts[account]
		s.activeMu.Unlock()
		found = true
		if active < limit {
			available[account] = active
		} else {
			saturated = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if !found && u.Encrypted {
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
	reservation, err := s.router.PickEligible(ctx, class, p.Stored, available)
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

const (
	// uploadPiecesInFlight is how many SavePiece calls one part keeps running.
	uploadPiecesInFlight = 4
	// The durable pieces_confirmed checkpoint trails the confirmed prefix by
	// at most 8 MiB or about a second while the producer is running.
	piecePersistPieces   = 16
	piecePersistInterval = time.Second
)

type pieceJob struct {
	index int
	data  []byte
	owner *sync.WaitGroup
}

// piecePipeline keeps up to uploadPiecesInFlight pieces of one part in flight
// as a sliding window. Pieces may finish out of order; only the contiguous
// prefix of successful pieces is ever recorded as confirmed, so a resume never
// skips a piece Telegram did not acknowledge.
type piecePipeline struct {
	s       *server
	ctx     context.Context
	cancel  context.CancelCauseFunc // stops ctx on failure; nil for resumable uploads
	u       upload
	p       *uploadPart
	publish bool
	account int64
	fileID  int64
	total   int
	queue   chan pieceJob
	workers sync.WaitGroup

	mu        sync.Mutex
	done      map[int]bool
	confirmed int
	failed    error // the first failure
	failedAt  int   // the lowest failed piece while failed is set

	lastFlush time.Time
}

func (s *server) startPiecePipeline(ctx context.Context, u upload, p *uploadPart, publish bool) *piecePipeline {
	pipe := &piecePipeline{s: s, ctx: ctx, u: u, p: p, publish: publish, account: *p.Account, fileID: p.FileID, total: p.Pieces,
		queue: make(chan pieceJob, 2*uploadPiecesInFlight), done: make(map[int]bool), confirmed: p.ConfirmedPieces,
		lastFlush: time.Now()}
	// A resumable upload still sends the pieces before a failure, so that its
	// client continues from there. A whole-body upload is lost: stop at once.
	if u.streamOwner != "" {
		pipe.ctx, pipe.cancel = context.WithCancelCause(ctx)
	}
	for range uploadPiecesInFlight {
		pipe.workers.Go(pipe.work)
	}
	return pipe
}

func (pipe *piecePipeline) work() {
	for job := range pipe.queue {
		if err := pipe.ctx.Err(); err != nil {
			// A skipped piece is missing, so it has to count as failed.
			pipe.complete(job.index, err)
		} else if !pipe.unreachable(job.index) {
			pipe.complete(job.index, pipe.save(job))
		}
		job.owner.Done()
	}
}

// save sends one piece. Whole-body uploads wait out a short FloodWait: their
// client would have to send everything again, while the piece is still here.
// The pause is reported at once, so that other uploads avoid the account.
func (pipe *piecePipeline) save(job pieceJob) error {
	send := func() error {
		return pipe.s.storage.SavePiece(pipe.ctx, tg.AccountID(pipe.account), pipe.fileID, job.index, pipe.total, job.data)
	}
	if pipe.u.streamOwner == "" {
		return send()
	}
	return waitForAccount(pipe.ctx, func(err error) bool {
		if !errors.As(err, new(tg.FloodWait)) || pipe.unreachable(job.index) {
			return false
		}
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(pipe.ctx), 5*time.Second)
		defer cancel()
		_ = pipe.s.router.Report(writeCtx, pipe.account, err)
		return true
	}, send)
}

func (pipe *piecePipeline) complete(index int, err error) {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	if err != nil {
		if pipe.cancel != nil && errors.Is(context.Cause(pipe.ctx), errPipeAborted) {
			return // The producer's error is the cause, not the account.
		}
		if pipe.failed == nil {
			pipe.failed, pipe.failedAt = err, index
			if pipe.cancel != nil {
				pipe.cancel(err)
			}
		}
		pipe.failedAt = min(pipe.failedAt, index)
		return
	}
	pipe.done[index] = true
	for pipe.done[pipe.confirmed] {
		delete(pipe.done, pipe.confirmed)
		pipe.confirmed++
	}
}

// unreachable reports that the confirmed prefix can no longer grow to include
// piece index, because an earlier one failed. A piece before the failure still
// has to be sent: its worker may have taken it from the queue but not started
// yet, and dropping it would throw away every later piece already saved.
func (pipe *piecePipeline) unreachable(index int) bool {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	return pipe.failed != nil && index > pipe.failedAt
}

func (pipe *piecePipeline) err() error {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	return pipe.failed
}

func (pipe *piecePipeline) prefix() int {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	return pipe.confirmed
}

// send queues one piece. Its bytes must stay unchanged until owner.Wait
// returns. Only the producer goroutine calls send, checkpoint and finish.
func (pipe *piecePipeline) send(index int, data []byte, owner *sync.WaitGroup) error {
	if err := pipe.err(); err != nil {
		return err
	}
	owner.Add(1)
	select {
	case pipe.queue <- pieceJob{index: index, data: data, owner: owner}:
	case <-pipe.ctx.Done():
		owner.Done()
		if err := pipe.err(); err != nil {
			return err
		}
		return pipe.ctx.Err()
	}
	return pipe.checkpoint()
}

// checkpoint persists the confirmed prefix every piecePersistPieces pieces or
// piecePersistInterval. Completing the part is left to finish, which enqueues
// finalization in the same transaction.
func (pipe *piecePipeline) checkpoint() error {
	confirmed, p := pipe.prefix(), pipe.p
	if confirmed == p.ConfirmedPieces || confirmed >= p.Pieces ||
		(confirmed-p.ConfirmedPieces < piecePersistPieces && time.Since(pipe.lastFlush) < piecePersistInterval) {
		return nil
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(pipe.ctx), 5*time.Second)
	defer cancel()
	if _, err := pipe.s.db.ExecContext(writeCtx, pipe.s.db.Rebind("UPDATE upload_parts SET pieces_confirmed = ? WHERE upload_id = ? AND part_no = ?"),
		confirmed, pipe.u.ID, p.No); err != nil {
		return err
	}
	p.ConfirmedPieces, pipe.lastFlush = confirmed, time.Now()
	return nil
}

// finish waits for every queued piece and persists the confirmed prefix. It
// returns the first piece failure or a database error.
func (pipe *piecePipeline) finish() error {
	if pipe.cancel != nil {
		defer pipe.cancel(nil)
	}
	close(pipe.queue)
	pipe.workers.Wait()
	s, u, p := pipe.s, pipe.u, pipe.p
	confirmed, failed := pipe.prefix(), pipe.err()
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(pipe.ctx), 5*time.Second)
	defer cancel()
	if failed != nil {
		_ = s.router.Report(writeCtx, pipe.account, failed)
		var flood tg.FloodWait
		if confirmed == 0 && errors.As(failed, &flood) {
			// Any successful out-of-order pieces belong to the old account.
			_, err := s.db.ExecContext(writeCtx, s.db.Rebind(`UPDATE upload_parts SET account_id = NULL, channel_id = NULL, tg_file_id = ?
				WHERE upload_id = ? AND part_no = ?`), s.storage.NewUploadID(), u.ID, p.No)
			if err != nil {
				return err
			}
		}
	}
	if confirmed == p.ConfirmedPieces {
		return failed
	}
	query := s.db.Rebind("UPDATE upload_parts SET pieces_confirmed = ? WHERE upload_id = ? AND part_no = ?")
	// Whole-body streams (protocol uploads, archive jobs, imports) publish
	// their parts themselves and hold the upload lock until they are done, so
	// a finalize_upload job could only wait for them. Unverified ones
	// (publish=false) must not be published before their EOF digest check.
	if confirmed < p.Pieces || u.streamOwner != "" || u.importItem != 0 || !pipe.publish {
		if _, err := s.db.ExecContext(writeCtx, query, confirmed, u.ID, p.No); err != nil {
			return err
		}
		p.ConfirmedPieces = confirmed
		return failed
	}
	err := s.db.InTx(writeCtx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(writeCtx, query, confirmed, u.ID, p.No); err != nil {
			return err
		}
		_, err := s.jobs.EnqueueTx(writeCtx, tx, finalizeUploadJob, copyPayload{u.ID, u.Owner},
			jobs.Dedupe(finalizeUploadJob+":"+strconv.FormatInt(u.ID, 10)))
		return err
	})
	if err == nil {
		p.ConfirmedPieces = confirmed
	}
	return err
}

// pieceBuffers back one streaming part as two alternating sets, so segment
// N+1 is read, hashed and encrypted while segment N's pieces are in flight.
// Each set holds a segment's stored bytes and the piece that spans into it
// from the previous segment. Encrypted streams share one plaintext buffer:
// in-flight pieces only reference ciphertext. The worst case (encrypted) is
// one plaintext segment, two ciphertext segments and two pieces, within
// config.UploadSlotBytes.
type pieceBuffers struct {
	size   int64
	plain  [2][]byte
	stored [2][]byte
	carry  [2][]byte
}

// Slots already account for the configured upload budget. Retain at most
// one buffer group per slot and at most a quarter of the runtime memory limit.
func newPiecePool(slots int) chan *pieceBuffers {
	return make(chan *pieceBuffers, min(int64(slots), debug.SetMemoryLimit(-1)/4/config.UploadSlotBytes))
}

func (s *server) takePieceBuffers(size int64, encrypted bool) *pieceBuffers {
	var b *pieceBuffers
	if size == contenthash.SegmentSize {
		select {
		case b = <-s.pieceBuffers:
		default:
		}
	}
	if b == nil {
		b = &pieceBuffers{size: size}
	}
	// Drop what this mode never uses so a retained group stays within budget.
	if encrypted {
		b.plain[1] = nil
	} else {
		b.stored = [2][]byte{}
	}
	return b
}

// set returns set k's plaintext buffer and its empty stored and carry slices,
// allocating them on first use.
func (b *pieceBuffers) set(k int, encrypted bool) (plain, stored, carry []byte) {
	pk := k
	if encrypted {
		pk = 0
		if b.stored[k] == nil {
			b.stored[k] = make([]byte, 0, tgcrypto.StoredSize(b.size))
		}
	}
	if b.plain[pk] == nil {
		b.plain[pk] = make([]byte, b.size)
	}
	if b.carry[k] == nil {
		b.carry[k] = make([]byte, 0, tg.PieceSize)
	}
	return b.plain[pk], b.stored[k][:0], b.carry[k][:0]
}

func (s *server) releasePieceBuffers(b *pieceBuffers) {
	if b.size != contenthash.SegmentSize || cap(s.pieceBuffers) == 0 {
		return
	}
	// The pipeline finished: no SavePiece call retains these bytes.
	for k := range 2 {
		clear(b.plain[k])
		clear(b.stored[k][:cap(b.stored[k])])
		clear(b.carry[k][:cap(b.carry[k])])
	}
	select {
	case s.pieceBuffers <- b:
	default:
	}
}

func (s *server) streamPieces(ctx context.Context, u upload, p *uploadPart, start, end int64, body io.Reader, readDeadline func()) error {
	return s.streamPiecesWithPublish(ctx, u, p, start, end, body, readDeadline, true)
}

func (s *server) streamPiecesWithPublish(ctx context.Context, u upload, p *uploadPart, start, end int64, body io.Reader, readDeadline func(), publish bool) error {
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
	// pending holds stored bytes not yet sent because they do not fill a piece.
	var pending []byte
	if u.Encrypted && start > 0 && start == p.ChunkConfirmed {
		// If no piece crossed the previous request boundary yet, join its
		// persisted ciphertext suffix to the first segment in this request.
		missing := streamOffset - int64(p.ConfirmedPieces)*tg.PieceSize
		if missing > 0 {
			if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT chunk_tail FROM upload_parts
				WHERE upload_id = ? AND part_no = ?`), u.ID, p.No).Scan(&pending); err != nil {
				return err
			}
			if missing >= tg.PieceSize || int64(len(pending)) != missing {
				return errors.New("invalid encrypted chunk checkpoint")
			}
		}
	}
	buffers := s.takePieceBuffers(min(end-start, contenthash.SegmentSize), u.Encrypted)
	defer s.releasePieceBuffers(buffers)
	// owners[k] counts the queued pieces referencing buffer set k.
	var owners [2]sync.WaitGroup
	pipe := s.startPiecePipeline(ctx, u, p, publish)
	next := p.ConfirmedPieces // the next piece to queue
	last := 0
	produce := func() error {
		for at, k := start, 0; at < end; k ^= 1 {
			if err := pipe.err(); err != nil {
				return err
			}
			// Set k last held segment N-2. Wait for its pieces before reuse.
			owners[k].Wait()
			last = k
			plain, stored, carry := buffers.set(k, u.Encrypted)
			segment := plain[:min(int64(len(plain)), end-at)]
			readDeadline()
			if _, err := io.ReadFull(body, segment); err != nil {
				if u.importItem != 0 {
					return err
				}
				return bodyReadError(err)
			}
			if encrypter != nil {
				if p.No == 1 && at == 0 {
					stored = append(stored, u.Header...)
				}
				var err error
				stored, err = encrypter.EncryptBlocks(stored, segment, (p.Offset+at)/tgcrypto.BlockSize, u.Size)
				if err != nil {
					return err
				}
			} else {
				stored = segment
			}
			if err := s.stageSegment(ctx, u, p, at, segment, stored); err != nil {
				return err
			}
			skip := clamp(int64(next)*tg.PieceSize-streamOffset-int64(len(pending)), 0, int64(len(stored)))
			streamOffset += int64(len(stored))
			stored = stored[skip:]
			if len(pending) > 0 {
				take := min(tg.PieceSize-len(pending), len(stored))
				carry = append(append(carry, pending...), stored[:take]...)
				stored, pending = stored[take:], carry
				if len(carry) == tg.PieceSize {
					if err := pipe.send(next, carry, &owners[k]); err != nil {
						return err
					}
					next, pending = next+1, nil
				}
			}
			for len(stored) >= tg.PieceSize {
				if err := pipe.send(next, stored[:tg.PieceSize], &owners[k]); err != nil {
					return err
				}
				next, stored = next+1, stored[tg.PieceSize:]
			}
			if len(stored) > 0 {
				pending = stored
			}
			at += int64(len(segment))
		}
		if end == p.Size && len(pending) > 0 {
			if err := pipe.send(next, pending, &owners[last]); err != nil {
				return err
			}
			next, pending = next+1, nil
		}
		return nil
	}
	err := produce()
	if err != nil && pipe.cancel != nil {
		pipe.cancel(errPipeAborted)
	}
	finished := pipe.finish()
	if err != nil {
		// A Telegram failure is the root cause of a producer stop.
		if finished != nil && pipe.err() != nil {
			return finished
		}
		return err
	}
	if finished != nil {
		return finished
	}
	if encrypter != nil && end < p.Size {
		if int64(p.ConfirmedPieces)*tg.PieceSize+int64(len(pending)) != streamOffset {
			return errors.New("invalid encrypted chunk checkpoint")
		}
		// Acknowledge the request only after its remaining ciphertext is
		// durable. Piece progress and segment digests were persisted first.
		_, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET chunk_confirmed = ?, chunk_tail = ?
			WHERE upload_id = ? AND part_no = ?`), end, pending, u.ID, p.No)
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
	meta := caption.Meta{Path: prefix + "/" + u.Name, User: username, ID: u.UID, Part: p.No, Parts: parts,
		Offset: p.Offset, Size: u.Size, MTime: u.MTime.Unix(), PartHash: ph, Encrypted: u.Encrypted}
	if parts == 1 {
		// A single part knows the file's content hash already: post the final
		// caption, so finishing the upload needs no caption edit.
		meta.ContentHash = fmt.Sprintf("%x", blake3.Sum256(p.PlainDigests))
	}
	meta, err = s.uploadCaptionMeta(ctx, u, meta)
	if err != nil {
		return err
	}
	c, digest, err := s.encodeCaptionDigest(ctx, meta)
	if err != nil {
		return err
	}
	ref := tg.Peer{ChannelID: telegram}
	acct := tg.AccountID(*p.Account)
	if err := s.markPartSendingCaption(ctx, u.ID, p, digest); err != nil {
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
			result, err = scanNode(tx.QueryRowContext(ctx, s.db.Rebind("SELECT "+s.nodeFields()+" FROM nodes n WHERE n.uid = ? AND n.user_id = ?"), u.UID, u.Owner))
			return err
		}
		if state != "uploading" {
			return sql.ErrNoRows
		}
		parent := int64(0)
		if u.Parent != nil {
			parent = *u.Parent
		}
		_, prefix, err := s.ancestors(ctx, tx, u.Owner, parent)
		if err != nil {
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
		final, err := s.finalCaptionPosted(ctx, tx, u, parts, prefix, hash, id)
		if err != nil {
			return err
		}
		if final {
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE file_parts SET caption_rev_applied =
				(SELECT caption_rev FROM nodes WHERE id = ?) WHERE node_id = ?`), id, id); err != nil {
				return err
			}
		} else if _, err := s.jobs.EnqueueTx(ctx, tx, captionJob, nil, jobs.Dedupe(captionJob)); err != nil {
			return err
		}
		result, err = s.activeNode(ctx, tx, u.Owner, id)
		return err
	})
	return &result, err
}

// finalCaptionPosted reports whether the caption posted with a single-part
// upload already equals what caption sync would write for the new node id:
// same mode, path, owner, flags and content hash. Anything else, including a
// rename or a caption mode change since posting, leaves the edit to the job.
func (s *server) finalCaptionPosted(ctx context.Context, tx *sql.Tx, u upload, parts []uploadPart, prefix, hash string, id int64) (bool, error) {
	if len(parts) != 1 || parts[0].Hash == nil {
		return false, nil
	}
	var posted []byte
	if err := tx.QueryRowContext(ctx, s.db.Rebind("SELECT caption_digest FROM upload_parts WHERE upload_id = ? AND part_no = 1"),
		u.ID).Scan(&posted); err != nil || len(posted) == 0 {
		return false, err
	}
	defs, err := s.settingsFrom(ctx, tx)
	if err != nil {
		return false, err
	}
	meta := caption.Meta{Path: prefix + "/" + u.Name, ID: u.UID, Part: 1, Parts: 1, Offset: parts[0].Offset, Size: u.Size,
		MTime: u.MTime.Unix(), PartHash: *parts[0].Hash, ContentHash: hash, Encrypted: u.Encrypted}
	if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT u.username, n.is_starred, n.is_archived, n.is_hidden
		FROM nodes n JOIN users u ON u.id = n.user_id WHERE n.id = ?`), id).Scan(&meta.User, &meta.Starred, &meta.Archived, &meta.Hidden); err != nil {
		return false, err
	}
	return bytes.Equal(posted, captionDigest(settingValue(defs, "caption-mode", "plain"), meta)), nil
}

// chunkBodyTimeout is how long a chunk waits for the client per s3PaceBytes.
var chunkBodyTimeout = time.Minute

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
	body := &uploadMeter{Reader: pacedBody(w, r, chunkBodyTimeout)}
	defer func() { s.recordBandwidth(ctx, owner, body.bytes, 0) }()
	partLock := &s.partLocks[(uint64(id)*31+uint64(no))%uint64(len(s.partLocks))]
	if !partLock.TryLock() {
		w.Header().Set("Retry-After", "1")
		problem(w, http.StatusTooManyRequests, "upload_busy", "Upload part is already in progress")
		return
	}
	defer partLock.Unlock()
	if err := s.acquireUploadSlot(ctx, owner); err != nil {
		if errors.Is(err, errUploadBusy) {
			w.Header().Set("Retry-After", "1")
			problem(w, http.StatusTooManyRequests, "upload_busy", "Upload concurrency limit reached")
		} else {
			failed(w, r, err)
		}
		return
	}
	defer s.releaseUploadSlot(owner)
	unlock, err := s.uploadLocks.acquire(ctx, id, false, true)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer unlock()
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
			if err := s.storeChunk(ctx, u, part, len(parts), auth.Username, start, end, body, func() {}); err != nil {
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

const (
	// uploadAutoMinConcurrency is the floor of the automatic upload limit.
	uploadAutoMinConcurrency = 4
	// uploadFairWindow is how long a refused user still counts as contending
	// for upload slots. It covers the 1 s Retry-After plus client jitter.
	uploadFairWindow = 10 * time.Second
)

// uploadConcurrency is the server-wide upload slot limit. An explicit setting
// (config or admin) wins. Otherwise it follows the total part admission of
// every enabled upload-capable account, at least uploadAutoMinConcurrency.
// Both are capped by the slots the upload memory budget allows.
func (s *server) uploadConcurrency(ctx context.Context, defs []setting) (int64, error) {
	budget := int64(cap(s.uploadWork))
	for _, d := range defs {
		if d.Key == "upload-concurrency" && d.explicit {
			return min(budget, d.Value.(int64)), nil
		}
	}
	var parts int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(max_concurrent_parts), 0) FROM accounts
		WHERE enabled = TRUE AND (kind = 'bot' OR is_premium = TRUE)`).Scan(&parts); err != nil {
		return 0, err
	}
	return min(budget, max(uploadAutoMinConcurrency, parts)), nil
}

// acquireUploadSlot takes one of the server-wide upload slots for owner.
// A lone user may use every slot. While several users hold slots or were
// recently refused one, each is limited to an equal share, so a heavy sync
// client cannot keep another user at 429 indefinitely: its released slots go
// to the waiting user's next retry.
func (s *server) acquireUploadSlot(ctx context.Context, owner int64) error {
	defs, err := s.settings(ctx)
	if err != nil {
		return err
	}
	limit, err := s.uploadConcurrency(ctx, defs)
	if err != nil {
		return err
	}
	s.uploadSlots.Lock()
	defer s.uploadSlots.Unlock()
	if s.uploadUsers == nil {
		s.uploadUsers, s.uploadWaiting = make(map[int64]int), make(map[int64]time.Time)
	}
	now := time.Now()
	contenders := int64(len(s.uploadUsers))
	for id, at := range s.uploadWaiting {
		if now.Sub(at) > uploadFairWindow {
			delete(s.uploadWaiting, id)
		} else if s.uploadUsers[id] == 0 && id != owner {
			contenders++
		}
	}
	if s.uploadUsers[owner] == 0 {
		contenders++
	}
	share := (limit + contenders - 1) / contenders
	if int64(len(s.uploadWork)) >= limit || int64(s.uploadUsers[owner]) >= share {
		s.uploadWaiting[owner] = now
		return errUploadBusy
	}
	delete(s.uploadWaiting, owner)
	s.uploadUsers[owner]++
	s.uploadWork <- struct{}{}
	return nil
}

// extraUploadSlot takes one more upload slot for an owner that holds one and
// could use another. Unlike acquireUploadSlot it leaves half of the slots to
// other uploads and yields to every user who is waiting.
func (s *server) extraUploadSlot(ctx context.Context, owner int64) bool {
	defs, err := s.settings(ctx)
	if err != nil {
		return false
	}
	limit, err := s.uploadConcurrency(ctx, defs)
	if err != nil {
		return false
	}
	s.uploadSlots.Lock()
	defer s.uploadSlots.Unlock()
	if s.uploadUsers[owner] == 0 || int64(len(s.uploadWork)) >= limit/2 {
		return false
	}
	for id, at := range s.uploadWaiting {
		if id != owner && time.Since(at) <= uploadFairWindow {
			return false
		}
	}
	s.uploadUsers[owner]++
	s.uploadWork <- struct{}{}
	return true
}

func (s *server) releaseUploadSlot(owner int64) {
	s.uploadSlots.Lock()
	defer s.uploadSlots.Unlock()
	if s.uploadUsers[owner] <= 1 {
		delete(s.uploadUsers, owner)
	} else {
		s.uploadUsers[owner]--
	}
	<-s.uploadWork
}

func (s *server) storeChunk(ctx context.Context, u upload, part *uploadPart, count int, username string,
	start, end int64, body io.Reader, readDeadline func()) error {
	return s.streamChunk(ctx, u, part, count, username, start, end, body, readDeadline, true)
}

// routePart selects the route of a part and admits it to its account. done
// gives the admission back. An owner's parts are routed one at a time, so that
// parts starting together see each other and go to different accounts. A part
// that turns out to be posted already (Message is set) needs no admission.
func (s *server) routePart(ctx context.Context, u upload, part *uploadPart) (telegram int64, done func(), err error) {
	if !part.Sending { // reconciling an uncertain post can take minutes
		lock := &s.routeLocks[uint64(u.Owner)%uint64(len(s.routeLocks))]
		lock.Lock()
		defer lock.Unlock()
	}
	telegram, err = s.selectUploadRoute(ctx, u, part)
	if err != nil || part.Message != nil {
		return telegram, func() {}, err
	}
	done, err = s.admitPart(ctx, *part.Account)
	return telegram, done, err
}

// streamChunk stores [start, end) of part. Unless publish is set, a completed
// part waits for publishStreamedPart.
func (s *server) streamChunk(ctx context.Context, u upload, part *uploadPart, count int, username string,
	start, end int64, body io.Reader, readDeadline func(), publish bool) error {
	telegram, done, err := s.routePart(ctx, u, part)
	if err != nil {
		return err
	}
	defer done()
	if part.Message != nil {
		return nil
	}
	if start != part.confirmed(u) {
		return errUploadRestart
	}
	err = s.streamPiecesWithPublish(ctx, u, part, start, end, body, readDeadline, publish)
	if err != nil {
		return err
	}
	switch {
	case end < part.Size || !publish:
		return nil
	case u.streamOwner != "":
		return s.publishStreamedPart(ctx, u, part, count, username)
	default:
		return s.publishPart(ctx, u, part, count, telegram, username)
	}
}

// publishStreamedPart posts a completely saved part of a whole-body upload,
// which nobody could resume, and waits out a short pause of its account.
// Posting is one call, so it needs no part admission slot.
func (s *server) publishStreamedPart(ctx context.Context, u upload, part *uploadPart, count int, username string) error {
	return waitForAccount(ctx, func(error) bool { return true }, func() error {
		telegram, err := s.selectUploadRoute(ctx, u, part)
		if err != nil || part.Message != nil {
			return err
		}
		return s.publishPart(ctx, u, part, count, telegram, username)
	})
}

func chunkError(w http.ResponseWriter, r *http.Request, err error) {
	var unavailable accounts.ErrNoAccount
	switch {
	case errors.As(err, &unavailable):
		retryAfter(w, unavailable.RetryAt)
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
	case clientReadTimeout(err):
		problem(w, http.StatusRequestTimeout, "request_timeout", "The chunk body stopped arriving")
	case telegramTransient(err):
		w.Header().Set("Retry-After", "2")
		problem(w, http.StatusServiceUnavailable, "telegram_unavailable", "Telegram is temporarily unreachable")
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
