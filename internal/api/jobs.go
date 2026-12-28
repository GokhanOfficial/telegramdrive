package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

const (
	// quickRetries is how many failed runs a maintenance job retries with the
	// queue's backoff before it settles on its schedule.
	quickRetries = 6
	// maxChannelFailures bounds the calls a run spends on a channel that
	// keeps failing for a reason that does not name the channel or account.
	maxChannelFailures = 10
)

// maintain runs a sweep that some channel may keep failing forever. After
// quickRetries it waits for the next scheduled run instead of using up the
// queue's attempts, so the failure stays visible on one retrying job rather
// than on a growing list of dead ones.
func maintain(kind string, run jobs.Handler) jobs.Handler {
	return func(ctx context.Context, j *jobs.Job) error {
		err := run(ctx, j)
		if err == nil || ctx.Err() != nil || j.Attempts < quickRetries {
			return err
		}
		var permanent jobs.Permanent
		if _, paused := pauseEnd(err); paused || errors.As(err, &permanent) {
			return err
		}
		return jobs.RetryAfter{At: time.Now().Add(maintenanceEvery[kind]), Cause: err}
	}
}

// sweep collects the failures of one maintenance run. A run attempts every
// item once and goes on past failures, so one unusable message, channel or
// account does not hold up the others.
type sweep struct {
	failures int
	err      error     // first failure that waiting for an account cannot fix
	paused   error     // failure whose pause ends first
	retryAt  time.Time // when that pause ends
	broken   map[int64]bool
	streak   map[int64]int  // failures of a channel in a row
	flooded  map[int64]bool // channels on which one account drew a FloodWait
}

// fail records a failed item.
func (r *sweep) fail(err error) {
	r.failures++
	at, paused := pauseEnd(err)
	switch {
	case !paused && r.err == nil:
		r.err = err
	case paused && (r.paused == nil || at.Before(r.retryAt)):
		r.paused, r.retryAt = err, at
	}
}

// failChannel records a failed call to a channel. An error that any other
// call to the channel would meet as well leaves the channel out of the rest
// of the run. After the first FloodWait the channel's other accounts may go on
// with its next item; a second one means that the channel itself is limited.
func (r *sweep) failChannel(channel int64, err error) {
	r.fail(err)
	_, paused := pauseEnd(err)
	var flood tg.FloodWait
	if errors.As(err, &flood) && !r.flooded[channel] {
		if r.flooded == nil {
			r.flooded = make(map[int64]bool)
		}
		r.flooded[channel] = true
		return
	}
	broken := paused || errors.Is(err, tg.ErrForbidden) || errors.Is(err, tg.ErrAuthRevoked)
	if !broken && !errors.Is(err, tg.ErrNotFound) && !errors.Is(err, tg.ErrOutcomeUnknown) {
		if r.streak == nil {
			r.streak = make(map[int64]int)
		}
		r.streak[channel]++
		broken = r.streak[channel] >= maxChannelFailures
	}
	if broken {
		if r.broken == nil {
			r.broken = make(map[int64]bool)
		}
		r.broken[channel] = true
	}
}

func (r *sweep) channelOK(channel int64) { delete(r.streak, channel) }

// result is the run's outcome for the job queue. Pauses decide when to retry
// only if nothing else failed.
func (r *sweep) result() error {
	switch {
	case r.failures == 0:
		return nil
	case r.err != nil:
		return fmt.Errorf("%d failed, first: %w", r.failures, r.err)
	default:
		return jobs.RetryAfter{At: r.retryAt, Cause: fmt.Errorf("%d waiting for an account: %w", r.failures, r.paused)}
	}
}

// pauseEnd reports when err says the operation can be tried again.
func pauseEnd(err error) (time.Time, bool) {
	var after jobs.RetryAfter
	var unavailable accounts.ErrNoAccount
	var flood tg.FloodWait
	switch {
	case errors.As(err, &after):
		return after.At, true
	case errors.As(err, &unavailable) && !unavailable.RetryAt.IsZero():
		return unavailable.RetryAt, true
	case errors.As(err, &flood):
		return time.Now().Add(flood.RetryDelay()), true
	}
	return time.Time{}, false
}

// fatalError marks a failure, usually of the database, that concerns every
// item of a run and not just the current one.
type fatalError struct{ error }

func (e fatalError) Unwrap() error { return e.error }

// stopError returns the error that must end a run after an item returned
// err, or nil if the run may go on.
func stopError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err() // shutdown or a lost lease
	}
	var fatal fatalError
	if errors.As(err, &fatal) {
		return err
	}
	return nil
}

func (s *server) selectIDs(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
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
			captionJob:         maintain(captionJob, s.syncCaptions),
			expiredUploadJob:   maintain(expiredUploadJob, s.expireUploads),
			trashPurgeJob:      maintain(trashPurgeJob, s.purgeTrash),
			vaultPublishJob:    maintain(vaultPublishJob, s.publishVaults),
			channelRolloverJob: maintain(channelRolloverJob, s.rolloverChannels),
			folderSizeJob:      s.refreshFolderSizes,
			accountHealthJob:   s.checkAccounts,
			dbBackupJob:        s.backup,
			copyJob:            s.runCopy,
			finalizeUploadJob:  s.finalizeReadyUpload,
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
				if _, err := s.jobs.PruneDead(ctx, 30*24*time.Hour); err != nil && ctx.Err() == nil {
					logger.Error("prune failed jobs", "error", err)
				}
				nextPrune = now.Add(time.Hour)
			}
			if err := s.rearmImports(ctx, now); err != nil && ctx.Err() == nil {
				logger.Error("resume Telegram imports", "error", err)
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

// captionQuery selects the next out-of-date part after a (node, part) cursor,
// leaving out the given number of channels.
func captionQuery(broken int) string {
	query := `SELECT n.id, p.channel_id, c.telegram_id, p.message_id, p.account_id,
		n.caption_rev, u.username, n.uid, p.part_no, (SELECT COUNT(*) FROM file_parts p2 WHERE p2.node_id = n.id),
		p.plain_offset, n.size, n.modified_at, p.part_hash, COALESCE(n.content_hash, ''), n.encrypted,
		n.is_starred, n.is_archived, n.is_hidden
		FROM file_parts p JOIN nodes n ON p.node_id = n.id JOIN users u ON u.id = n.user_id
		JOIN channels c ON c.id = p.channel_id AND c.owner_user_id = n.user_id
		WHERE p.caption_rev_applied < n.caption_rev AND n.trashed_at IS NULL AND (p.node_id, p.part_no) > (?, ?)`
	if broken > 0 {
		query += " AND p.channel_id NOT IN (?" + strings.Repeat(",?", broken-1) + ")"
	}
	return query + " ORDER BY p.node_id, p.part_no LIMIT 1"
}

// nextCaption returns the next part to edit after the last one attempted.
func (s *server) nextCaption(ctx context.Context, last captionTarget, broken map[int64]bool) (captionTarget, error) {
	args := []any{last.node, last.meta.Part}
	for channel := range broken {
		args = append(args, channel)
	}
	var target captionTarget
	err := s.db.QueryRowContext(ctx, s.db.Rebind(captionQuery(len(broken))), args...).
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
	var run sweep
	var target captionTarget
	for {
		var err error
		target, err = s.nextCaption(ctx, target, run.broken)
		if errors.Is(err, sql.ErrNoRows) {
			return run.result()
		}
		if err != nil {
			return err
		}
		encoded, err := s.targetCaption(ctx, target)
		if errors.Is(err, sql.ErrNoRows) {
			// The file or one of its folders is gone or in the trash.
			run.fail(fmt.Errorf("caption of node %d: folder path: %w", target.node, err))
			continue
		}
		if errors.Is(err, caption.ErrPathTooLong) || errors.Is(err, caption.ErrMetaInvalid) ||
			errors.Is(err, caption.ErrPathInvalid) || errors.Is(err, caption.ErrNameInvalid) {
			slog.Warn("caption sync: skipping unencodable part", "node_id", target.node, "part_no", target.meta.Part, "err", err)
			if err := s.captionApplied(ctx, target); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err // settings, database or a locked master key
		}
		// Message ids are channel-wide, so "not found" from one account holds
		// against accounts without access. An account that failed for another
		// reason might still have reached the message: ask again later.
		var missing, unanswered bool
		err = s.withChannelAccount(ctx, target.channel, target.account, false, func(account tg.AccountID) error {
			err := s.storage.EditCaption(ctx, account, target.ref, encoded)
			if errors.Is(err, tg.ErrNotFound) {
				missing = true
			} else if !errors.Is(err, tg.ErrForbidden) {
				unanswered = true
			}
			return err
		})
		if stop := stopError(ctx, err); stop != nil {
			return stop
		}
		switch {
		case err == nil:
			run.channelOK(target.channel)
		case missing && !unanswered:
			slog.Warn("caption sync: message is gone, its caption cannot be updated",
				"node_id", target.node, "part_no", target.meta.Part, "channel_id", target.channel, "message_id", target.ref.MessageID)
			run.channelOK(target.channel)
		case missing:
			// The channel itself still answers: keep syncing its other parts.
			run.fail(err)
			continue
		default:
			run.failChannel(target.channel, err)
			continue
		}
		if err := s.captionApplied(ctx, target); err != nil {
			return err
		}
	}
}

// targetCaption encodes the caption target's message should have.
func (s *server) targetCaption(ctx context.Context, target captionTarget) (string, error) {
	var parent, owner int64
	var name string
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT COALESCE(parent_id, 0), name, user_id FROM nodes WHERE id = ?"), target.node).
		Scan(&parent, &name, &owner); err != nil {
		return "", err
	}
	_, path, err := s.ancestors(ctx, s.db, owner, parent)
	if err != nil {
		return "", err
	}
	target.meta.Path = path + "/" + name
	if target.revision > 1 { // Revision 1 is the caption of the upload itself.
		target.meta.Edited = time.Now().Unix()
	}
	return s.encodeCaption(ctx, target.meta)
}

// captionApplied records that target's revision needs no further edit.
func (s *server) captionApplied(ctx context.Context, target captionTarget) error {
	_, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE file_parts SET caption_rev_applied = ?
		WHERE node_id = ? AND part_no = ? AND caption_rev_applied < ?`), target.revision, target.node, target.meta.Part, target.revision)
	return err
}

// withChannelAccount makes call with the channel's accounts in turn until one
// succeeds. A FloodWait ends the attempt at once and is returned: Telegram
// limits channels as well as accounts, so asking the others right away could
// pause every one of them. If all fail because they have no access, an earlier
// pause of another account is returned as accounts.ErrNoAccount. Otherwise the
// last account's error is returned.
func (s *server) withChannelAccount(ctx context.Context, channel int64, fallback *int64, botsOnly bool, call func(tg.AccountID) error) error {
	ids, err := s.channelAccounts(ctx, channel, fallback, botsOnly)
	if err != nil {
		return fatalError{err}
	}
	err = tg.ErrForbidden
	for _, account := range ids {
		callErr := call(account)
		if callErr == nil || errors.Is(callErr, tg.ErrOutcomeUnknown) || errors.Is(callErr, errPostedPartNotFound) {
			return callErr
		}
		err = callErr
		var flood tg.FloodWait
		flooded := errors.As(callErr, &flood)
		if flooded || errors.Is(callErr, tg.ErrAuthRevoked) {
			if reportErr := s.router.Report(ctx, int64(account), callErr); reportErr != nil {
				// Without the recorded pause the account could be called early.
				return fatalError{errors.Join(callErr, reportErr)}
			}
		}
		if flooded || stopError(ctx, callErr) != nil {
			return callErr
		}
	}
	if !errors.Is(err, tg.ErrForbidden) && !errors.Is(err, tg.ErrAuthRevoked) {
		return err
	}
	until, pauseErr := s.channelPause(ctx, channel, botsOnly)
	if pauseErr != nil {
		return fatalError{pauseErr}
	}
	if until.IsZero() {
		return err
	}
	return fmt.Errorf("%w: %w", err, accounts.ErrNoAccount{RetryAt: until})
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

// orphanGrace keeps expireUploads away from a whole-body upload that another
// PostgreSQL server has created but not locked yet.
const orphanGrace = time.Minute

// abandonedUploads selects the uploads to purge. Nobody can resume a whole-body
// stream of a process that is gone, so it does not wait for its expiry. Other
// processes can share a PostgreSQL database: a live stream of theirs holds its
// upload lock, which the caller has to try.
func (s *server) abandonedUploads(now time.Time) (string, []any) {
	where := `state = 'cancelled' OR (state = 'uploading' AND expires_at <= ?)
		OR (state = 'uploading' AND lease_owner LIKE 'protocol:%' AND lease_owner <> ?`
	args := []any{now, s.streamOwner}
	if s.db.Dialect == db.Postgres {
		where += " AND updated_at <= ?"
		args = append(args, now.Add(-orphanGrace))
	}
	return "(" + where + "))", args
}

func (s *server) expireUploads(ctx context.Context, _ *jobs.Job) error {
	now := time.Now().UTC()
	abandoned, args := s.abandonedUploads(now)
	if err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`DELETE FROM upload_parts WHERE upload_id IN
			(SELECT id FROM upload_sessions WHERE state = 'completed' AND expires_at <= ?)`), now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM upload_sessions WHERE state = 'completed' AND expires_at <= ?"), now)
		return err
	}); err != nil {
		return err
	}
	var run sweep
	var cursor int64
	for {
		var id int64
		err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id FROM upload_sessions
			WHERE id > ? AND `+abandoned+` ORDER BY id LIMIT 1`), append([]any{cursor}, args...)...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return run.result()
		}
		if err != nil {
			return err
		}
		cursor = id
		release, err := s.lockUpload(ctx, id, false)
		if err != nil {
			return err
		}
		if release == nil {
			continue
		}
		// Deleting its posts can take several runs. Give the name and the quota
		// back at once.
		_, err = s.db.ExecContext(ctx, s.db.Rebind(`UPDATE upload_sessions SET state = 'cancelled', updated_at = ?
			WHERE id = ? AND state = 'uploading'`), now, id)
		if err == nil {
			err = s.purgeUpload(ctx, &run, id)
		}
		release()
		if err != nil {
			return err
		}
	}
}

// purgeUpload deletes the posts of an abandoned upload, then the upload. It
// records failed posts in run, keeps their rows for a later run, and returns
// only errors that must end the run.
func (s *server) purgeUpload(ctx context.Context, run *sweep, id int64) error {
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
	pending := false
	for _, p := range parts {
		if p.Channel != nil && (p.Message != nil || p.Sending) {
			if run.broken[*p.Channel] {
				pending = true
				continue
			}
			err := s.deleteUploadPost(ctx, u, &p)
			if stop := stopError(ctx, err); stop != nil {
				return stop
			}
			if err != nil {
				run.failChannel(*p.Channel, err)
				pending = true
				continue
			}
			run.channelOK(*p.Channel)
		}
		const remove = "DELETE FROM upload_parts WHERE upload_id = ? AND part_no = ?"
		if p.Channel != nil && p.Message != nil {
			err = s.deletePosted(ctx, *p.Channel, remove, id, p.No)
		} else {
			_, err = s.db.ExecContext(ctx, s.db.Rebind(remove), id, p.No) // never posted, so never counted
		}
		if err != nil {
			return err
		}
	}
	if pending {
		return nil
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
	release, err := s.lockUpload(ctx, id, false)
	if err != nil {
		return err
	}
	if release == nil {
		return uploadLocked()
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

// uploadLocked puts a job off while a request works on its upload. Waiting
// for the lock would occupy one of the few job workers for as long as the
// request takes.
func uploadLocked() error {
	return jobs.RetryAfter{At: time.Now().Add(2 * time.Second), Cause: errors.New("the upload is in use")}
}

func retryAccountJob(err error) error {
	var unavailable accounts.ErrNoAccount
	if errors.As(err, &unavailable) && !unavailable.RetryAt.IsZero() {
		return jobs.RetryAfter{At: unavailable.RetryAt, Cause: err}
	}
	return err
}
