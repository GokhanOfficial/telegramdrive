package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const (
	folderSizeJob    = "folder_sizes"
	captionJob       = "caption_sync"
	expiredUploadJob = "expired_uploads"
	accountHealthJob = "account_health"
)

// maintenanceEvery is how often each maintenance job is scheduled. Requests
// enqueue the work they need promptly (a cancelled upload, a new channel's
// vault, a rename's captions); these runs catch expiry, retention and
// retries. caption_sync is only scheduled while a caption is out of date.
var maintenanceEvery = map[string]time.Duration{
	captionJob:         5 * time.Minute,
	expiredUploadJob:   5 * time.Minute,
	vaultPublishJob:    5 * time.Minute,
	channelRolloverJob: 5 * time.Minute,
	trashPurgeJob:      15 * time.Minute,
	accountHealthJob:   time.Minute, // deduplicated against a run an hour ahead
}

// captionsDirty reports whether caption sync has a part to edit.
func (s *server) captionsDirty(ctx context.Context) (bool, error) {
	var dirty bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM file_parts p JOIN nodes n ON p.node_id = n.id
		JOIN channels c ON c.id = p.channel_id AND c.owner_user_id = n.user_id
		WHERE p.caption_rev_applied < n.caption_rev AND n.trashed_at IS NULL)`).Scan(&dirty)
	return dirty, err
}

func (s *server) startJobs(logger *slog.Logger) func() {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	// One import at a time, independently of maintenance and vault publication.
	running.Go(func() {
		jobs.Run(ctx, s.jobs, map[string]jobs.Handler{importJob: s.runImport}, jobs.WorkerOpts{Logger: logger})
	})
	running.Go(func() { s.pollImports(ctx, logger) })
	running.Add(2)
	go func() {
		defer running.Done()
		jobs.Run(ctx, s.jobs, map[string]jobs.Handler{
			folderSizeJob: s.refreshFolderSizes,
			captionJob:    s.syncCaptions, expiredUploadJob: s.expireUploads, accountHealthJob: s.checkAccounts, trashPurgeJob: s.purgeTrash, vaultPublishJob: s.publishVaults, copyJob: s.runCopy, dbBackupJob: s.backup, finalizeUploadJob: s.finalizeReadyUpload, channelRolloverJob: s.rolloverChannels,
		}, jobs.WorkerOpts{Concurrency: 2, Logger: logger})
	}()
	go func() {
		defer running.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var lastFolderSize, nextBackupCheck, nextPrune time.Time
		next := make(map[string]time.Time)
		for {
			now := time.Now()
			if !now.Before(nextPrune) {
				if _, err := s.jobs.PruneDone(ctx, 24*time.Hour); err != nil && ctx.Err() == nil {
					logger.Error("prune completed jobs", "error", err)
				}
				nextPrune = now.Add(time.Hour)
			}
			var kinds []string
			if interval, err := s.folderSizeInterval(ctx); err != nil {
				if ctx.Err() == nil {
					logger.Error("check folder size interval", "error", err)
				}
			} else if interval == 0 {
				lastFolderSize = time.Time{}
			} else if now.Sub(lastFolderSize) >= interval {
				kinds = append(kinds, folderSizeJob)
			}
			for _, kind := range []string{captionJob, expiredUploadJob, accountHealthJob, trashPurgeJob, vaultPublishJob, channelRolloverJob} {
				if now.Before(next[kind]) {
					continue
				}
				next[kind] = now.Add(maintenanceEvery[kind])
				if kind == captionJob {
					if dirty, err := s.captionsDirty(ctx); err != nil || !dirty {
						if err != nil && ctx.Err() == nil {
							logger.Error("check caption sync", "error", err)
						}
						continue
					}
				}
				kinds = append(kinds, kind)
			}
			if time.Now().After(nextBackupCheck) && s.config.DataDir != "" && (s.db.Dialect == db.SQLite || s.config.Database.DSN != "") {
				kinds = append(kinds, dbBackupJob)
				nextBackupCheck = time.Now().Add(time.Hour)
			}
			for _, kind := range kinds {
				runAt := time.Now()
				if kind == accountHealthJob {
					runAt = runAt.Add(time.Hour)
				}
				if _, err := s.jobs.Enqueue(ctx, kind, nil, jobs.At(runAt), jobs.Dedupe(kind)); err != nil {
					if ctx.Err() == nil {
						logger.Error("schedule maintenance job", "kind", kind)
					}
				} else if kind == folderSizeJob {
					lastFolderSize = now
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		running.Wait()
	}
}

type captionTarget struct {
	node, channel int64
	account       *int64
	ref           tg.MessageRef
	revision      int64
	meta          caption.Meta
}

const nextCaptionQuery = `SELECT n.id, p.channel_id, c.telegram_id, p.message_id, p.account_id,
		n.caption_rev, u.username, n.uid, p.part_no, (SELECT COUNT(*) FROM file_parts p2 WHERE p2.node_id = n.id),
		p.plain_offset, n.size, n.modified_at, p.part_hash, COALESCE(n.content_hash, ''), n.encrypted,
		n.is_starred, n.is_archived, n.is_hidden
		FROM file_parts p JOIN nodes n ON p.node_id = n.id JOIN users u ON u.id = n.user_id
		JOIN channels c ON c.id = p.channel_id AND c.owner_user_id = n.user_id
		WHERE p.caption_rev_applied < n.caption_rev AND n.trashed_at IS NULL ORDER BY p.node_id, p.part_no LIMIT 1`

func (s *server) nextCaption(ctx context.Context) (captionTarget, error) {
	var target captionTarget
	err := s.db.QueryRowContext(ctx, nextCaptionQuery).
		Scan(&target.node, &target.channel, &target.ref.Channel, &target.ref.MessageID, &target.account,
			&target.revision, &target.meta.User, &target.meta.ID, &target.meta.Part, &target.meta.Parts,
			&target.meta.Offset, &target.meta.Size, newTimeUnix(&target.meta.MTime), &target.meta.PartHash,
			&target.meta.ContentHash, &target.meta.Encrypted, &target.meta.Starred, &target.meta.Archived, &target.meta.Hidden)
	return target, err
}

type unixTime struct{ value *int64 }

func newTimeUnix(v *int64) unixTime { return unixTime{value: v} }
func (t unixTime) Scan(v any) error {
	ts, ok := v.(time.Time)
	if !ok {
		return errors.New("invalid timestamp")
	}
	*t.value = ts.Unix()
	return nil
}

func (s *server) syncCaptions(ctx context.Context, _ *jobs.Job) error {
	for {
		target, err := s.nextCaption(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var parent *int64
		var name string
		var owner int64
		if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT parent_id, name, user_id FROM nodes WHERE id = ?"), target.node).
			Scan(&parent, &name, &owner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		parentID := int64(0)
		if parent != nil {
			parentID = *parent
		}
		_, path, err := s.ancestors(ctx, s.db, owner, parentID)
		if err != nil {
			return err
		}
		target.meta.Path = path + "/" + name
		encoded, err := s.encodeCaption(ctx, target.meta)
		if err != nil {
			if errors.Is(err, caption.ErrPathTooLong) || errors.Is(err, caption.ErrMetaInvalid) ||
				errors.Is(err, caption.ErrPathInvalid) || errors.Is(err, caption.ErrNameInvalid) {
				slog.Warn("caption sync: skipping unencodable part", "node_id", target.node, "part_no", target.meta.Part, "err", err)
				if _, uerr := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE file_parts SET caption_rev_applied = ?
					WHERE node_id = ? AND part_no = ? AND caption_rev_applied < ?`), target.revision, target.node, target.meta.Part, target.revision); uerr != nil {
					return uerr
				}
				continue
			}
			return err
		}
		if err := s.withChannelAccount(ctx, target.channel, target.account, false, func(account tg.AccountID) error {
			return s.storage.EditCaption(ctx, account, target.ref, encoded)
		}); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE file_parts SET caption_rev_applied = ?
			WHERE node_id = ? AND part_no = ? AND caption_rev_applied < ?`), target.revision, target.node, target.meta.Part, target.revision); err != nil {
			return err
		}
	}
}

func (s *server) withChannelAccount(ctx context.Context, channel int64, fallback *int64, botsOnly bool, call func(tg.AccountID) error) error {
	ids, err := s.channelAccounts(ctx, channel, fallback, botsOnly)
	if err != nil {
		return err
	}
	err = tg.ErrForbidden
	for _, account := range ids {
		callErr := call(account)
		if callErr == nil || errors.Is(callErr, tg.ErrOutcomeUnknown) || errors.Is(callErr, errPostedPartNotFound) {
			return callErr
		}
		// Retain a retryable Telegram pause across failed fallbacks.
		var flood tg.FloodWait
		if !errors.As(err, &flood) {
			err = callErr
		}
		if errors.As(callErr, &flood) || errors.Is(callErr, tg.ErrAuthRevoked) {
			_ = s.router.Report(ctx, int64(account), callErr)
		}
	}
	return err
}

func (s *server) cancelUpload(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid upload ID")
		return
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	err = s.abortUpload(r.Context(), owner, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) abortUpload(ctx context.Context, owner, id int64) error {
	release, err := s.lockUpload(ctx, id, true)
	if err != nil {
		return err
	}
	defer release()
	return s.cancelUploadLocked(ctx, owner, id)
}

func (s *server) cancelUploadLocked(ctx context.Context, owner, id int64) error {
	return s.db.InTx(ctx, func(tx *sql.Tx) error {
		var updated int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE upload_sessions SET state = 'cancelled', updated_at = ?
			WHERE id = ? AND user_id = ? AND state IN ('uploading', 'cancelled') RETURNING id`), time.Now().UTC(), id, owner).Scan(&updated); err != nil {
			return err
		}
		_, err := s.jobs.EnqueueTx(ctx, tx, expiredUploadJob, nil, jobs.Dedupe(expiredUploadJob))
		return err
	})
}

func (s *server) expireUploads(ctx context.Context, _ *jobs.Job) error {
	now := time.Now().UTC()
	if err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`DELETE FROM upload_parts WHERE upload_id IN
			(SELECT id FROM upload_sessions WHERE state = 'completed' AND expires_at <= ?)`), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM upload_sessions WHERE state = 'completed' AND expires_at <= ?"), now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM sessions WHERE expires_at <= ?"), now)
		return err
	}); err != nil {
		return err
	}
	var cursor int64
	var retry error
	for {
		var id int64
		err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id FROM upload_sessions
			WHERE id > ? AND (state = 'cancelled' OR (state = 'uploading' AND expires_at <= ?))
			ORDER BY id LIMIT 1`), cursor, now).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return retry
		}
		if err != nil {
			return errors.Join(retry, err)
		}
		cursor = id
		release, err := s.lockUpload(ctx, id, false)
		if err == nil && release != nil {
			err = s.purgeUpload(ctx, id)
			release()
		}
		if err != nil {
			// Keep the first error for visibility and move on to later sessions.
			// A retryable pause should still control the maintenance schedule.
			err = retryAccountJob(err)
			var flood tg.FloodWait
			var after jobs.RetryAfter
			if retry == nil || errors.As(err, &flood) || errors.As(err, &after) {
				retry = err
			}
		}
	}
}

func (s *server) purgeUpload(ctx context.Context, id int64) error {
	var u upload
	u.ID = id
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT uid, state, user_id FROM upload_sessions WHERE id = ?`), id).Scan(&u.UID, &u.State, &u.Owner)
	if errors.Is(err, sql.ErrNoRows) || u.State == "completed" {
		return nil
	}
	if err != nil {
		return err
	}
	parts, err := s.uploadParts(ctx, id)
	if err != nil {
		return err
	}
	var pending error
	for _, p := range parts {
		if p.Channel != nil && (p.Message != nil || p.Sending) {
			if err := s.deleteUploadPost(ctx, u, &p); err != nil {
				pending = errors.Join(pending, retryAccountJob(err))
				continue
			}
		}
		if _, err := s.db.ExecContext(ctx, s.db.Rebind("DELETE FROM upload_parts WHERE upload_id = ? AND part_no = ?"), id, p.No); err != nil {
			return errors.Join(pending, err)
		}
	}
	if pending != nil {
		return pending
	}
	_, err = s.db.ExecContext(ctx, s.db.Rebind("DELETE FROM upload_sessions WHERE id = ?"), id)
	return err
}

func (s *server) deleteUploadPost(ctx context.Context, u upload, p *uploadPart) error {
	var telegram int64
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT telegram_id FROM channels WHERE id = ? AND owner_user_id = ?"), *p.Channel, u.Owner).Scan(&telegram); err != nil {
		return err
	}
	if p.Message == nil {
		message, err := s.findPostedPart(ctx, u, p, tg.Peer{ChannelID: telegram})
		if errors.Is(err, errPostedPartNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.recordPostedPart(ctx, u, p, "", message); err != nil {
			return err
		}
	}
	return s.withChannelAccount(ctx, *p.Channel, p.Account, false, func(account tg.AccountID) error {
		return s.storage.DeleteMessages(ctx, account, telegram, []int{int(*p.Message)})
	})
}

func (s *server) checkAccounts(ctx context.Context, _ *jobs.Job) error {
	accounts, err := s.accounts.List(ctx)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if !a.Enabled || a.PausedUntil.After(time.Now()) {
			continue
		}
		info, err := s.storage.Self(ctx, tg.AccountID(a.ID))
		if err != nil {
			_ = s.router.Report(ctx, a.ID, err)
			continue
		}
		if _, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE accounts SET is_premium = ?, telegram_username = COALESCE(NULLIF(?, ''), telegram_username), last_error = NULL WHERE id = ?"), info.Premium && !info.Bot, info.Username, a.ID); err != nil {
			return err
		}
		if info.Bot || info.Premium {
			_, _ = s.syncChannelAccess(ctx, a.OwnerUserID, a.ID, 0)
		}
	}
	return nil
}

type jobView struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	State     string    `json:"state"`
	Summary   string    `json:"summary"`
	Attempts  int       `json:"attempts"`
	RunAt     time.Time `json:"run_at"`
	LastError *string   `json:"last_error"`
	Created   time.Time `json:"created_at"`
	Updated   time.Time `json:"updated_at"`
}

func (s *server) listJobs(w http.ResponseWriter, r *http.Request, _ user, _ string) {
	params := r.URL.Query()
	where := " WHERE TRUE"
	switch params.Get("state") {
	case "":
	case "queued":
		where += " AND state = 'pending' AND last_error IS NULL"
	case "retrying":
		where += " AND state = 'pending' AND last_error IS NOT NULL"
	case "running":
		where += " AND state = 'running'"
	case "done":
		where += " AND state = 'done'"
	case "failed":
		where += " AND state = 'dead'"
	default:
		problem(w, http.StatusBadRequest, "invalid_state", "Invalid job state")
		return
	}
	limit := 200
	if raw := params.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 500 {
			problem(w, http.StatusBadRequest, "invalid_limit", "Invalid page size")
			return
		}
	}
	ctx := r.Context()
	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs"+where).Scan(&total); err != nil {
		failed(w, r, err)
		return
	}
	var args []any
	if raw := params.Get("cursor"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 1 {
			problem(w, http.StatusBadRequest, "invalid_cursor", "Invalid job cursor")
			return
		}
		where += " AND id < ?"
		args = append(args, id)
	}
	query := `SELECT id,kind,state,attempts,run_at,last_error,created_at,COALESCE(finished_at,created_at)
		FROM jobs` + where + " ORDER BY id DESC LIMIT ?"
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(query), append(args, limit+1)...)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]jobView, 0, limit)
	for rows.Next() {
		var entry jobView
		var id int64
		var updated nullableTime
		if err := rows.Scan(&id, &entry.Kind, &entry.State, &entry.Attempts, &entry.RunAt, &entry.LastError,
			&entry.Created, &updated); err != nil {
			failed(w, r, err)
			return
		}
		entry.ID = strconv.FormatInt(id, 10)
		entry.Updated = *updated.value
		entry.Summary = strings.ReplaceAll(entry.Kind, "_", " ")
		switch entry.State {
		case "pending":
			entry.State = "queued"
			if entry.LastError != nil {
				entry.State = "retrying"
			}
		case "dead":
			entry.State = "failed"
		}
		items = append(items, entry)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		value := items[len(items)-1].ID
		next = &value
	}
	respond(w, http.StatusOK, map[string]any{"items": items, "total": total, "next_cursor": next})
}

const finalizeUploadJob = "finalize_upload"

func (s *server) finalizeReadyUpload(ctx context.Context, j *jobs.Job) error {
	var payload copyPayload
	if err := json.Unmarshal(j.Payload, &payload); err != nil {
		return jobs.Permanent{Cause: err}
	}
	id, owner := payload.Upload, payload.Owner
	release, err := s.lockUpload(ctx, id, true)
	if err != nil {
		return err
	}
	defer release()
	u, err := s.uploadByID(ctx, owner, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (u.State != "uploading" || u.CopySource != nil || !u.Expires.After(time.Now()))) {
		return nil
	}
	if err != nil {
		return err
	}
	parts, err := s.uploadParts(ctx, id)
	if err != nil {
		return err
	}
	var username string
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT username FROM users WHERE id = ?"), owner).Scan(&username); err != nil {
		return err
	}
	for _, p := range parts {
		if p.Message != nil || p.ConfirmedPieces != p.Pieces {
			continue
		}
		channel, err := s.selectUploadRoute(ctx, u, &p)
		if errors.Is(err, errUploadReplan) {
			continue // The client can cancel and obtain a fresh part plan.
		}
		if err != nil {
			return retryAccountJob(err)
		}
		if p.Message != nil || p.ConfirmedPieces != p.Pieces {
			continue
		}
		done, err := s.admitPart(ctx, *p.Account)
		if err != nil {
			return retryAccountJob(err)
		}
		err = s.publishPart(ctx, u, &p, len(parts), channel, username)
		done()
		if errors.Is(err, tg.ErrUploadExpired) || errors.Is(err, tg.ErrUploadIncomplete) {
			continue // Client will restart this part from offset zero.
		}
		if err != nil {
			return err
		}
	}
	_, err = s.finishUpload(ctx, u)
	return err
}

func retryAccountJob(err error) error {
	var unavailable accounts.ErrNoAccount
	if errors.As(err, &unavailable) && !unavailable.RetryAt.IsZero() {
		return jobs.RetryAfter{At: unavailable.RetryAt, Cause: err}
	}
	return err
}
