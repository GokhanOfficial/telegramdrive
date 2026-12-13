package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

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
	ids := make([]int64, 0, len(body.IDs))
	seen := make(map[int64]bool)
	if len(body.IDs) == 0 || len(body.IDs) > 500 {
		problem(w, http.StatusBadRequest, "invalid_selection", "Invalid node selection")
		return nil, false
	}
	for _, raw := range body.IDs {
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
	_, err := tx.ExecContext(ctx, s.db.Rebind(subtree+`UPDATE nodes SET trashed_at = ?, trash_root_id = ?
		WHERE id IN (SELECT id FROM subtree) AND trashed_at IS NULL`), id, owner, owner, now, id)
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
		for _, id := range ids {
			var parent *int64
			var name string
			var purging bool
			if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT parent_id, name, purging FROM nodes
				WHERE id = ? AND user_id = ? AND trashed_at IS NOT NULL AND (trash_root_id = id OR trash_root_id IS NULL)`),
				id, owner).Scan(&parent, &name, &purging); err != nil {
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
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE nodes SET trashed_at = NULL, trash_root_id = NULL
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

func (s *server) purgeTrash(ctx context.Context, _ *jobs.Job) error {
	defs, err := s.settings(ctx)
	if err != nil {
		return err
	}
	retention := time.Duration(settingValue(defs, "trash-days", int64(30))) * 24 * time.Hour
	if _, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE nodes SET purging = TRUE WHERE trashed_at <= ?
		AND (trash_root_id = id OR trash_root_id IS NULL)`), time.Now().UTC().Add(-retention)); err != nil {
		return err
	}
	for {
		var id, owner int64
		err := s.db.QueryRowContext(ctx, "SELECT id, user_id FROM nodes WHERE purging = TRUE ORDER BY id LIMIT 1").Scan(&id, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.purgeTree(ctx, owner, id); err != nil {
			return err
		}
	}
}

func (s *server) purgeTree(ctx context.Context, owner, root int64) error {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(subtree+"SELECT id FROM subtree ORDER BY LENGTH(suffix) DESC, id DESC"), root, owner, owner)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	type deletion struct {
		telegram int64
		account  *int64
		ids      []int
	}
	groups := make(map[int64]*deletion)
	for _, id := range ids {
		var copying bool
		if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM upload_sessions
			WHERE copy_source_id = ? AND state = 'uploading' AND expires_at > ?)`), id, time.Now().UTC()).Scan(&copying); err != nil {
			return err
		}
		if copying {
			return jobs.RetryAfter{At: time.Now().Add(time.Minute), Cause: errors.New("copy of trashed file is still pending")}
		}
		parts, err := s.downloadParts(ctx, id)
		if err != nil {
			return err
		}
		for _, p := range parts {
			g := groups[p.channelID]
			if g == nil {
				g = &deletion{telegram: p.ref.Channel, account: p.account}
				groups[p.channelID] = g
			}
			g.ids = append(g.ids, p.ref.MessageID)
		}
	}
	for channel, g := range groups {
		for start := 0; start < len(g.ids); start += tg.MaxDeleteIDs {
			messageIDs := g.ids[start:min(len(g.ids), start+tg.MaxDeleteIDs)]
			if err := s.withChannelAccount(ctx, channel, g.account, false, func(acct tg.AccountID) error {
				return s.storage.DeleteMessages(ctx, acct, g.telegram, messageIDs)
			}); err != nil {
				return err
			}
		}
	}
	for _, id := range ids {
		if err := s.db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM file_parts WHERE node_id = ?"), id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE upload_sessions SET state = 'cancelled'
				WHERE parent_id = ? AND state = 'uploading'`), id); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM nodes WHERE user_id = ? AND id = ?"), owner, id)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
