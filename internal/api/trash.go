package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const (
	trashRetention = 30 * 24 * time.Hour
	trashPurgeJob  = "trash_purge"
)

var errPurging = errors.New("folder is being permanently deleted")

type selection struct {
	IDs []string `json:"ids"`
}

func selectionIDs(w http.ResponseWriter, r *http.Request) ([]int64, bool) {
	var body selection
	if !decode(w, r, &body) {
		return nil, false
	}
	return body.parseIDs(w)
}

func (body selection) parseIDs(w http.ResponseWriter) ([]int64, bool) {
	if len(body.IDs) == 0 || len(body.IDs) > 500 {
		problem(w, http.StatusBadRequest, "invalid_selection", "Invalid node selection")
		return nil, false
	}
	return parseNodeIDs(w, body.IDs)
}

// parseNodeIDs answers the request itself when an ID is invalid or repeated.
func parseNodeIDs(w http.ResponseWriter, values []string) ([]int64, bool) {
	ids := make([]int64, 0, len(values))
	seen := make(map[int64]bool)
	for _, raw := range values {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 || seen[id] {
			problem(w, http.StatusBadRequest, "invalid_id", "Invalid or repeated node ID")
			return nil, false
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, true
}

func (s *server) trashNodes(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	ids, ok := selectionIDs(w, r)
	if !ok {
		return
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	ctx := r.Context()
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		depth := make(map[int64]int, len(ids))
		for _, id := range ids {
			n, err := s.activeNode(ctx, tx, owner, id)
			if err != nil {
				return err
			}
			parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
			path, _, err := s.ancestors(ctx, tx, owner, parent)
			if err != nil {
				return err
			}
			depth[id] = len(path)
		}
		sort.SliceStable(ids, func(i, j int) bool { return depth[ids[i]] < depth[ids[j]] })
		now := time.Now().UTC()
		for _, id := range ids {
			if err := s.trashTree(ctx, tx, owner, id, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		failed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// trashTree runs under the owner's tree lock.
func (s *server) trashTree(ctx context.Context, tx *sql.Tx, owner, id int64, now time.Time) error {
	// A live node can still be marked for purging by an older version. Clear
	// that, or it would be deleted now instead of after the retention.
	_, err := tx.ExecContext(ctx, s.db.Rebind(subtree+`UPDATE nodes SET trashed_at = ?, trash_root_id = ?, purging = FALSE
		WHERE id IN (SELECT id FROM subtree) AND trashed_at IS NULL`), id, owner, owner, now, id)
	if err != nil {
		return err
	}
	// Queued copies into the folder can no longer finish. Uploads stay: their
	// client may still restore the folder and resume them.
	result, err := tx.ExecContext(ctx, s.db.Rebind(subtree+`UPDATE upload_sessions SET state = 'cancelled', updated_at = ?
		WHERE user_id = ? AND state = 'uploading' AND copy_source_id IS NOT NULL AND parent_id IN (SELECT id FROM subtree)`),
		id, owner, owner, now, owner)
	if err != nil {
		return err
	}
	if cancelled, err := result.RowsAffected(); err != nil {
		return err
	} else if cancelled != 0 {
		if _, err := s.jobs.EnqueueTx(ctx, tx, expiredUploadJob, nil, jobs.Dedupe(expiredUploadJob)); err != nil {
			return err
		}
	}
	// Later runs exclude trash. Preserve the last confirmation until recomputed after restore.
	_, err = tx.ExecContext(ctx, s.db.Rebind(`UPDATE folder_stats SET frozen = TRUE,
		computed_at = COALESCE((SELECT computed_at FROM folder_size_runs WHERE user_id = ? AND computed_at > folder_stats.computed_at), computed_at)
		WHERE NOT frozen AND node_id IN (SELECT id FROM nodes WHERE trash_root_id = ? AND kind = 'dir')`), owner, id)
	return err
}

func (s *server) restoreNodes(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	ids, ok := selectionIDs(w, r)
	if !ok {
		return
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	ctx := r.Context()
	result := make([]node, 0, len(ids))
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		root := `SELECT parent_id, name, purging FROM nodes
			WHERE id = ? AND user_id = ? AND trashed_at IS NOT NULL AND (trash_root_id = id OR trash_root_id IS NULL)`
		if s.db.Dialect == db.Postgres {
			// The purge decision must hold until the restore commits: a node
			// is either purged or restored, never both.
			root += " FOR UPDATE"
		}
		for _, id := range ids {
			var parent *int64
			var name string
			var purging bool
			if err := tx.QueryRowContext(ctx, s.db.Rebind(root), id, owner).Scan(&parent, &name, &purging); err != nil {
				return err
			}
			if purging {
				return errPurging
			}
			parentID := int64(0)
			if parent != nil {
				parentID = *parent
			}
			if _, _, err := s.ancestors(ctx, tx, owner, parentID); err != nil {
				return err
			}
			var conflict bool
			if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM nodes
				WHERE user_id = ? AND COALESCE(parent_id, 0) = ? AND name = ? AND trashed_at IS NULL)`),
				owner, parentID, name).Scan(&conflict); err != nil {
				return err
			}
			reserved, err := s.pendingName(ctx, tx, owner, parentID, name)
			if err != nil {
				return err
			}
			if conflict || reserved {
				return errNameConflict
			}
			// A newer version of the path can still be in the trash. Rewrite the
			// restored captions so that recovery finds this one newest. Recovered
			// nodes start at revision 0, and revision 1 means never edited.
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE nodes SET trashed_at = NULL, trash_root_id = NULL,
				caption_rev = caption_rev + CASE WHEN kind <> 'file' THEN 0 WHEN caption_rev = 0 THEN 2 ELSE 1 END
				WHERE user_id = ? AND (id = ? OR trash_root_id = ?)`), owner, id, id); err != nil {
				return err
			}
			n, err := s.activeNode(ctx, tx, owner, id)
			if err != nil {
				return err
			}
			result = append(result, n)
		}
		_, err := s.jobs.EnqueueTx(ctx, tx, captionJob, nil, jobs.Dedupe(captionJob))
		return err
	})
	if errors.Is(err, errPurging) {
		problem(w, http.StatusConflict, "purging", "Item is being permanently deleted")
		return
	}
	if err != nil {
		relocationError(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"nodes": result})
}

func (s *server) deleteTrash(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	ids, ok := selectionIDs(w, r)
	if !ok {
		return
	}
	s.schedulePurge(w, r, auth, ids)
}

func (s *server) emptyTrash(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	s.schedulePurge(w, r, auth, nil)
}

func (s *server) schedulePurge(w http.ResponseWriter, r *http.Request, auth user, ids []int64) {
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	ctx := r.Context()
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		if len(ids) == 0 {
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE nodes SET purging = TRUE WHERE user_id = ?
				AND trashed_at IS NOT NULL AND (trash_root_id = id OR trash_root_id IS NULL)`), owner); err != nil {
				return err
			}
		}
		for _, id := range ids {
			var updated int64
			if err := tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE nodes SET purging = TRUE WHERE user_id = ?
				AND id = ? AND trashed_at IS NOT NULL AND (trash_root_id = id OR trash_root_id IS NULL) RETURNING id`),
				owner, id).Scan(&updated); err != nil {
				return err
			}
		}
		_, err := s.jobs.EnqueueTx(ctx, tx, trashPurgeJob, nil, jobs.Dedupe(trashPurgeJob))
		return err
	})
	if err != nil {
		failed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// purgingQuery selects the next root to purge. A live node is never one,
// even if it is marked.
func (s *server) purgingQuery() string {
	if s.db.Dialect == db.SQLite {
		return "SELECT id, user_id FROM nodes WHERE purging = 1 AND trashed_at IS NOT NULL AND id > ? ORDER BY id LIMIT 1"
	}
	return "SELECT id, user_id FROM nodes WHERE purging = TRUE AND trashed_at IS NOT NULL AND id > $1 ORDER BY id LIMIT 1"
}

// expireTrash marks the roots whose retention has ended for purging. Marking
// is final: from then on a restore is refused. It takes the tree lock, like
// every other change of the trash, so it cannot slip into a running restore.
func (s *server) expireTrash(ctx context.Context, before time.Time) error {
	const expired = "trashed_at <= ? AND purging = FALSE AND (trash_root_id = id OR trash_root_id IS NULL)"
	owners, err := s.selectIDs(ctx, "SELECT DISTINCT user_id FROM nodes WHERE "+expired, before)
	if err != nil {
		return err
	}
	for _, owner := range owners {
		if err := s.db.InTx(ctx, func(tx *sql.Tx) error {
			if err := s.lockTree(ctx, tx, owner); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE nodes SET purging = TRUE WHERE "+expired+" AND user_id = ?"), before, owner)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) purgeTrash(ctx context.Context, _ *jobs.Job) error {
	defs, err := s.settings(ctx)
	if err != nil {
		return err
	}
	retention := time.Duration(settingValue(defs, "trash-days", int64(30))) * 24 * time.Hour
	if err := s.expireTrash(ctx, time.Now().UTC().Add(-retention)); err != nil {
		return err
	}
	var run sweep
	var cursor int64
	for {
		var id, owner int64
		err := s.db.QueryRowContext(ctx, s.purgingQuery(), cursor).Scan(&id, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return run.result()
		}
		if err != nil {
			return err
		}
		cursor = id
		if err := s.purgeTree(ctx, &run, owner, id); err != nil {
			return err
		}
	}
}

// purgeTree deletes the subtree's messages, then its nodes. A part's row goes
// only once Telegram has deleted its message, and the nodes only once all
// parts are gone, so a root that could not be finished keeps exactly the work
// that is left. Failures are recorded in run; purgeTree returns only errors
// that must end the run.
//
// The root is marked for purging, so no restore can bring any of the subtree
// back meanwhile.
func (s *server) purgeTree(ctx context.Context, run *sweep, owner, root int64) error {
	var live int
	if err := s.db.QueryRowContext(ctx, s.db.Rebind(subtree+`SELECT COUNT(*) FROM nodes
		WHERE id IN (SELECT id FROM subtree) AND trashed_at IS NULL`), root, owner, owner).Scan(&live); err != nil {
		return err
	}
	if live > 0 {
		run.fail(fmt.Errorf("purge of node %d refused: %d of its items are not in the trash", root, live))
		return nil
	}
	ids, err := s.selectIDs(ctx, subtree+"SELECT id FROM subtree ORDER BY LENGTH(suffix) DESC, id DESC", root, owner, owner)
	if err != nil {
		return err
	}
	type deletion struct {
		telegram int64
		account  *int64
		ids      []int
	}
	groups := make(map[int64]*deletion)
	// Keep parameter counts bounded. The subtree order puts descendants
	// before their parents even across transaction boundaries.
	const batch = 200
	for start := 0; start < len(ids); start += batch {
		in, args := purgeBatch(ids[start:min(start+batch, len(ids))])
		var copying bool
		if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM upload_sessions
			WHERE copy_source_id IN `+in+` AND state = 'uploading' AND expires_at > ?)`), append(args, time.Now().UTC())...).Scan(&copying); err != nil {
			return err
		}
		if copying {
			run.fail(jobs.RetryAfter{At: time.Now().Add(time.Minute), Cause: errors.New("copy of trashed file is still pending")})
			return nil
		}
		// Resolve an eligible account once per deletion group below. Validate
		// channel ownership before making any Telegram calls.
		parts, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT p.channel_id, c.telegram_id, p.message_id, a.id,
			COALESCE(c.owner_user_id = ?, FALSE)
			FROM file_parts p JOIN channels c ON c.id = p.channel_id
			LEFT JOIN accounts a ON a.id = p.account_id AND a.owner_user_id = c.owner_user_id
			WHERE p.node_id IN `+in+` ORDER BY p.node_id, p.part_no`), append([]any{owner}, args...)...)
		if err != nil {
			return err
		}
		for parts.Next() {
			var channel, telegram int64
			var message int
			var account *int64
			var owned bool
			if err := parts.Scan(&channel, &telegram, &message, &account, &owned); err != nil {
				parts.Close()
				return err
			}
			if !owned {
				run.fail(fmt.Errorf("purge of node %d: %w: channel of another user", root, tg.ErrForbidden))
				return parts.Close()
			}
			g := groups[channel]
			if g == nil {
				g = &deletion{telegram: telegram, account: account}
				groups[channel] = g
			}
			g.ids = append(g.ids, message)
		}
		if err := parts.Err(); err != nil {
			parts.Close()
			return err
		}
		if err := parts.Close(); err != nil {
			return err
		}
	}
	complete := true
	for channel, g := range groups {
		for messages := range slices.Chunk(g.ids, tg.MaxDeleteIDs) {
			if run.broken[channel] {
				complete = false
				break
			}
			err := s.withChannelAccount(ctx, channel, g.account, false, func(acct tg.AccountID) error {
				return s.storage.DeleteMessages(ctx, acct, g.telegram, messages)
			})
			if stop := stopError(ctx, err); stop != nil {
				return stop
			}
			if err != nil {
				run.failChannel(channel, fmt.Errorf("purge of node %d: %w", root, err))
				complete = false
				continue
			}
			run.channelOK(channel)
			args := []any{channel}
			for _, id := range messages {
				args = append(args, id)
			}
			if err := s.deletePosted(ctx, channel, "DELETE FROM file_parts WHERE channel_id = ? AND message_id IN (?"+
				strings.Repeat(",?", len(messages)-1)+")", args...); err != nil {
				return err
			}
		}
	}
	if !complete {
		return nil
	}
	for start := 0; start < len(ids); start += batch {
		in, args := purgeBatch(ids[start:min(len(ids), start+batch)])
		if err := s.db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE upload_sessions SET state = 'cancelled' WHERE state = 'uploading' AND parent_id IN "+in), args...); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM nodes WHERE id IN "+in+" AND user_id = ? AND trashed_at IS NOT NULL"), append(args, owner)...)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func purgeBatch(ids []int64) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return "(?" + strings.Repeat(",?", len(ids)-1) + ")", args
}
