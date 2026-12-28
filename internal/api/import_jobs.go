package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const importJob = "telegram_import"

func (s *server) queueImportFiles(ctx context.Context, tx *sql.Tx, owner, id int64, files []tg.ImportFile) error {
	if len(files) == 0 {
		return nil
	}
	now := time.Now().UTC()
	var inserted bool
	for _, f := range files {
		result, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO import_items
 (session_id,user_id,source_chat_id,source_access_hash,source_message_id,filename,mime,size,state,created_at,updated_at)
 VALUES (?,?,?,?,?,?,?,?,'queued',?,?) ON CONFLICT(session_id,source_chat_id,source_message_id) DO NOTHING`),
			id, owner, f.ChatID, f.AccessHash, f.MessageID, f.Filename, f.MIME, f.Size, now, now)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		inserted = inserted || n > 0
	}
	if !inserted {
		return nil
	}
	_, err := s.jobs.EnqueueTx(ctx, tx, importJob, id, jobs.Dedupe(importJob+":"+strconv.FormatInt(id, 10)))
	return err
}

// maxImportWait bounds the pause between two jobs of a failing import.
const maxImportWait = 24 * time.Hour

// rearmImports gives imports with unfinished files a new job after theirs
// went dead, which leaves the items queued with nothing to run them. The nth
// dead job is followed by a pause of n hours, so an import that keeps failing
// (or crashing the process) is tried ever less often.
func (s *server) rearmImports(ctx context.Context, now time.Time) error {
	ids, err := s.selectIDs(ctx, `SELECT s.id FROM import_sessions s
 WHERE s.state IN ('listening','queued','running')
 AND EXISTS(SELECT 1 FROM import_items i WHERE i.session_id=s.id AND i.state IN ('queued','running'))
 AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.dedupe_key=? || CAST(s.id AS TEXT) AND j.state IN ('pending','running'))
 ORDER BY s.id`, importJob+":")
	if err != nil {
		return err
	}
	for _, id := range ids {
		key := importJob + ":" + strconv.FormatInt(id, 10)
		var dead int
		if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT COUNT(*) FROM jobs WHERE dedupe_key=? AND state='dead'`), key).Scan(&dead); err != nil {
			return err
		}
		if dead > 0 {
			var recent bool
			wait := min(time.Duration(dead)*time.Hour, maxImportWait)
			if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS(SELECT 1 FROM jobs WHERE dedupe_key=? AND state='dead' AND finished_at>?)`),
				key, now.UTC().Add(-wait)).Scan(&recent); err != nil {
				return err
			}
			if recent {
				continue
			}
		}
		// The job does nothing if the import is cancelled in the meantime.
		if _, err := s.jobs.Enqueue(ctx, importJob, id, jobs.Dedupe(key)); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) pollImports(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.pollListening(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("Unable to refresh Telegram import windows")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *server) pollListening(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT user_id,id FROM import_sessions WHERE state='listening' ORDER BY expires_at")
	if err != nil {
		return err
	}
	defer rows.Close()
	type key struct{ owner, id int64 }
	var sessions []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.owner, &k.id); err != nil {
			return err
		}
		sessions = append(sessions, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var first error
	for _, k := range sessions {
		if err := s.pollImport(ctx, k.owner, k.id); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (s *server) pollImport(ctx context.Context, owner, id int64) error {
	var account int64
	var start, end time.Time
	var enabled bool
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT s.account_id,s.created_at,s.expires_at,a.enabled
 FROM import_sessions s JOIN accounts a ON a.id=s.account_id AND a.owner_user_id=s.user_id AND a.kind='bot'
 WHERE s.id=? AND s.user_id=? AND s.mode='bot' AND s.state='listening'`), id, owner).Scan(&account, &start, &end, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	storage, ok := s.storage.(tg.ImportStorage)
	var files []tg.ImportFile
	var note string
	if !enabled || !ok {
		note = "Bot unavailable"
	} else {
		pollCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		inbox, err := storage.PollBotInbox(pollCtx, tg.AccountID(account), start.Unix())
		cancel()
		if err != nil {
			note = "Could not read bot inbox"
		} else {
			// Include the last partial tick, but never accept late messages.
			for _, f := range inbox {
				if f.Date < start.Unix() || !time.Unix(f.Date, 0).Before(end) {
					continue
				}
				if !validImportFile(f) {
					note = "Invalid attachment metadata"
					continue
				}
				files = append(files, f)
			}
		}
	}
	now := time.Now().UTC()
	return s.db.InTx(ctx, func(tx *sql.Tx) error {
		// Serialize with cancellation, expiry and worker state changes.
		res, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE import_sessions SET last_error=CASE WHEN ?='' THEN last_error ELSE ? END,updated_at=?
 WHERE id=? AND user_id=? AND state='listening'`), note, note, now, id, owner)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil || count == 0 {
			return err
		}
		if err := s.queueImportFiles(ctx, tx, owner, id, files); err != nil {
			return err
		}
		if !now.Before(end) || !enabled || !ok {
			return s.settleImport(ctx, tx, id, true)
		}
		return nil
	})
}

// Callers hold the session row lock. A listening window remains open even
// after its last item is published, until the five minutes elapse.
func (s *server) settleImport(ctx context.Context, tx *sql.Tx, id int64, closeWindow bool) error {
	_, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE import_sessions SET updated_at=?,
 last_error=CASE WHEN EXISTS(SELECT 1 FROM import_items WHERE session_id=? AND state='completed')
 AND NOT EXISTS(SELECT 1 FROM import_items WHERE session_id=? AND state IN ('failed','queued','running')) THEN '' ELSE last_error END,
 state=CASE
 WHEN state='listening' AND NOT ? THEN 'listening'
 WHEN EXISTS(SELECT 1 FROM import_items WHERE session_id=? AND state='running') THEN 'running'
 WHEN EXISTS(SELECT 1 FROM import_items WHERE session_id=? AND state='queued') THEN 'queued'
 WHEN EXISTS(SELECT 1 FROM import_items WHERE session_id=? AND state='completed') THEN 'completed'
 WHEN EXISTS(SELECT 1 FROM import_items WHERE session_id=? AND state='failed') THEN 'failed'
 ELSE 'expired' END WHERE id=? AND state IN ('listening','queued','running')`), time.Now().UTC(), id, id, closeWindow, id, id, id, id, id)
	return err
}

type importTask struct {
	id, owner, parent, account int64
	username                   string
	encrypt, enabled, root     bool
	file                       tg.ImportFile
	storage                    tg.ImportStorage
}

const (
	// importRetryLimit is how often an import item is tried again after a
	// failure on Telegram's side. The count is kept in memory: a restart only
	// grants more tries.
	importRetryLimit   = 5
	importRetryBackoff = 15 * time.Second
)

// retryImport counts a transient failure of an item and returns when to try it
// again, or the zero time once it failed too often.
func (s *server) retryImport(item int64) time.Time {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	n := s.importRetries[item]
	if n >= importRetryLimit {
		return time.Time{}
	}
	if s.importRetries == nil {
		s.importRetries = make(map[int64]int)
	}
	s.importRetries[item] = n + 1
	return time.Now().Add(importRetryBackoff << n)
}

func (s *server) forgetImportRetries(item int64) {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	delete(s.importRetries, item)
}

// reportImport records a pause or the loss of the account an import reads
// from, so that nothing else calls it meanwhile.
func (s *server) reportImport(ctx context.Context, account int64, err error) {
	if errors.As(err, new(tg.FloodWait)) || errors.Is(err, tg.ErrAuthRevoked) {
		_ = s.router.Report(context.WithoutCancel(ctx), account, err)
	}
}

func (t *importTask) lease() string { return "import:" + strconv.FormatInt(t.id, 10) }

func (s *server) nextImport(ctx context.Context, id int64) (*importTask, error) {
	var task importTask
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		var owner int64
		err := tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE import_sessions SET updated_at=?,
 state=CASE WHEN state='queued' THEN 'running' ELSE state END
 WHERE id=? AND state IN ('listening','queued','running') RETURNING user_id`), now, id).Scan(&owner)
		if err != nil {
			return err
		}
		f := &task.file
		err = tx.QueryRowContext(ctx, s.db.Rebind(`SELECT i.id,i.user_id,s.account_id,s.encrypt,COALESCE(s.target_parent_id,0),s.target_is_root,
 u.username,(a.enabled AND u.disabled_at IS NULL AND COALESCE(a.owner_user_id=s.user_id,FALSE) AND a.kind=CASE WHEN s.mode='bot' THEN 'bot' ELSE 'user' END),
 i.source_chat_id,i.source_access_hash,i.source_message_id,i.filename,i.mime,i.size
 FROM import_items i JOIN import_sessions s ON i.session_id=s.id AND s.user_id=i.user_id
 JOIN accounts a ON a.id=s.account_id JOIN users u ON u.id=s.user_id
 WHERE i.session_id=? AND i.user_id=? AND i.state IN ('queued','running') ORDER BY i.id LIMIT 1`), id, owner).
			Scan(&task.id, &task.owner, &task.account, &task.encrypt, &task.parent, &task.root, &task.username, &task.enabled,
				&f.ChatID, &f.AccessHash, &f.MessageID, &f.Filename, &f.MIME, &f.Size)
		if errors.Is(err, sql.ErrNoRows) {
			return s.settleImport(ctx, tx, id, false)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.db.Rebind(`UPDATE import_items SET state='running',error='',updated_at=? WHERE id=?`), now, task.id)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && task.id == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task.storage, _ = s.storage.(tg.ImportStorage)
	return &task, nil
}

func (s *server) runImport(ctx context.Context, job *jobs.Job) error {
	var id int64
	if err := json.Unmarshal(job.Payload, &id); err != nil || id <= 0 {
		return jobs.Permanent{Cause: errors.New("invalid import job")}
	}
	for {
		task, err := s.nextImport(ctx, id)
		if err != nil || task == nil {
			return err
		}
		err = s.importOne(ctx, task)
		if err == nil {
			s.forgetImportRetries(task.id)
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		state, note := "failed", "Telegram import failed"
		var retry time.Time
		var wait tg.FloodWait
		var unavailable accounts.ErrNoAccount
		switch {
		case errors.Is(err, errKeyLocked):
			note = "Master key locked"
			retry = time.Now().Add(15 * time.Second)
		case errors.Is(err, errVaultPending):
			note = "Waiting for vault publication"
			retry = time.Now().Add(15 * time.Second)
		case errors.Is(err, errUploadBusy):
			note = "Upload slots are busy"
			retry = time.Now().Add(15 * time.Second)
		case errors.As(err, &wait):
			note = "Telegram requested a pause"
			retry = time.Now().Add(wait.RetryDelay())
		case errors.As(err, &unavailable) && !unavailable.RetryAt.IsZero():
			note = "Waiting for an upload account"
			retry = unavailable.RetryAt
		case telegramTransient(err):
			// An uncertain post belongs to the cancelled upload of this run,
			// whose cleanup finds and deletes it.
			note = "Telegram is temporarily unreachable"
			retry = s.retryImport(task.id)
		case errors.Is(err, errQuota):
			note = "Storage quota exceeded"
		case errors.Is(err, errMissingParent), errors.Is(err, sql.ErrNoRows):
			note = "Destination folder unavailable"
		case errors.Is(err, tg.ErrNotFound):
			note = "Source file unavailable or changed"
		case errors.Is(err, tg.ErrForbidden):
			note = "Source account unavailable"
		case errors.Is(err, errSetupRequired):
			note = "Storage setup required"
		}
		if !retry.IsZero() {
			state = "queued"
		} else {
			s.forgetImportRetries(task.id)
		}
		now := time.Now().UTC()
		err = s.db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE import_sessions SET updated_at=?,last_error=? WHERE id=?`), now, note, id); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE import_items SET updated_at=?,state=CASE WHEN ?='queued' AND EXISTS
 (SELECT 1 FROM import_sessions WHERE id=? AND state='cancelled') THEN 'skipped' ELSE ? END,error=?
 WHERE id=? AND state='running'`), now, state, id, state, note, task.id)
			if err != nil {
				return err
			}
			if !retry.IsZero() {
				return s.settleImport(ctx, tx, id, false)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !retry.IsZero() {
			return jobs.RetryAfter{At: retry, Cause: errors.New(note)}
		}
	}
}

func (s *server) importOne(ctx context.Context, t *importTask) error {
	// A process killed mid-stream left its reservation behind. Restart that
	// import from byte zero and let normal upload cleanup reconcile any send.
	var previous int64
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id FROM upload_sessions WHERE user_id=? AND lease_owner=? AND state='uploading'`), t.owner, t.lease()).Scan(&previous)
	if err == nil {
		err = s.abortUpload(ctx, t.owner, previous)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !t.enabled || t.storage == nil {
		return tg.ErrForbidden
	}
	if t.parent == 0 && !t.root {
		return errMissingParent
	}
	if _, _, err := s.ancestors(ctx, s.db, t.owner, t.parent); err != nil {
		return err
	}
	if t.encrypt {
		if _, err := s.masterKey(); err != nil {
			return err
		}
	}
	d := protocolDrive{s: s, owner: t.owner, username: t.username}
	_, err = d.put(ctx, uploadRequest{telegramImport: t, parent: t.parent, conflict: "keep_both", name: t.file.Filename, mime: t.file.MIME, size: t.file.Size, mtime: time.Now().UTC()}, nil, func() {})
	return err
}

func (s *server) streamImport(ctx context.Context, t *importTask) (io.Reader, func()) {
	ctx, cancel := context.WithCancel(ctx)
	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := t.storage.ReadImportFile(ctx, tg.AccountID(t.account), t.file, writer)
		s.reportImport(ctx, t.account, err)
		_ = writer.CloseWithError(err)
	}()
	return reader, func() {
		cancel()
		_ = reader.Close()
		<-done
	}
}

// Reserve a message slot on a channel the source can already post to.
// Server-side copies consume storage quota but no uploaded bytes.
func (d protocolDrive) copyImport(ctx context.Context, u upload, p *uploadPart, t *importTask) (bool, error) {
	s := d.s
	var channel, telegram int64
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, u.Owner); err != nil {
			return err
		}
		defs, err := s.settingsFrom(ctx, tx)
		if err != nil {
			return err
		}
		limit := settingValue(defs, "channel-max-messages", defaultChannelMaxMessages)
		err = tx.QueryRowContext(ctx, s.db.Rebind(channelCapacity+`SELECT c.id,c.telegram_id FROM channel_capacity c
 JOIN account_channels ac ON ac.channel_id=c.id AND ac.is_admin=TRUE
 JOIN accounts a ON a.id=ac.account_id AND a.owner_user_id=c.owner_user_id
 WHERE a.id=? AND a.enabled=TRUE AND (a.kind='bot' OR a.is_premium=TRUE)
 AND (a.paused_until IS NULL OR a.paused_until<=?) AND c.active=TRUE AND c.occupied<?
 ORDER BY c.placement_seq,c.id LIMIT 1`), u.Owner, t.account, time.Now().UTC(), limit).Scan(&channel, &telegram)
		if errors.Is(err, sql.ErrNoRows) {
			return tg.ErrUnsupported
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET account_id=?,channel_id=? WHERE upload_id=? AND part_no=1`), t.account, channel, u.ID); err != nil {
			return err
		}
		return s.touchPlacement(ctx, tx, u.Owner, channel)
	})
	if errors.Is(err, tg.ErrUnsupported) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p.Account, p.Channel = &t.account, &channel
	_, prefix, err := s.ancestors(ctx, s.db, u.Owner, t.parent)
	if err != nil {
		return false, err
	}
	text, digest, err := s.encodeCaptionDigest(ctx, caption.Meta{User: d.username, ID: u.UID, Path: prefix + "/" + u.Name, Part: 1, Parts: 1, Size: u.Size, MTime: u.MTime.Unix(), PartHash: caption.UnhashedPart})
	if err != nil {
		return false, err
	}
	release, err := s.admitPart(ctx, t.account)
	if err != nil {
		return false, err
	}
	defer release()
	if err := s.markPartSendingCaption(ctx, u.ID, p, digest); err != nil {
		return false, err
	}
	ref, err := t.storage.CopyImportFile(ctx, tg.AccountID(t.account), t.file, tg.ChannelRef{ChannelID: telegram}, text)
	s.reportImport(ctx, t.account, err)
	if errors.Is(err, tg.ErrUnsupported) && !errors.Is(err, tg.ErrOutcomeUnknown) {
		// Give the normal stream router a fresh reservation and charge its bytes.
		_, err = s.db.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET account_id=NULL,channel_id=NULL,sending=FALSE,send_floor=NULL WHERE upload_id=? AND part_no=1`), u.ID)
		p.Account, p.Channel = nil, nil
		return false, err
	}
	if err != nil {
		return false, err
	}
	if ref.Channel != telegram || ref.MessageID <= 0 {
		return false, tg.ErrOutcomeUnknown
	}
	return true, s.recordPostedPart(ctx, u, p, caption.UnhashedPart, tg.Message{Ref: ref})
}
