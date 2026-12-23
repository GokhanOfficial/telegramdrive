package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
)

var errCycle = errors.New("cannot move a directory inside itself")

// subtree includes the root and every descendant, including trashed nodes
// whose original paths also change.
//
// CROSS JOIN keeps the recursive table in SQLite's outer loop. With a plain
// JOIN the planner, which has no statistics, picks an index on user_id and
// reads all of the user's nodes once per item of the subtree. PostgreSQL
// treats both forms alike. Every recursive tree query needs this.
const subtree = `WITH RECURSIVE subtree(id, suffix) AS (
	SELECT id, CAST('' AS TEXT) FROM nodes WHERE id = ? AND user_id = ?
	UNION ALL
	SELECT n.id, subtree.suffix || '/' || n.name
	FROM subtree CROSS JOIN nodes n WHERE n.parent_id = subtree.id AND n.user_id = ?
) `

func (s *server) lockTree(ctx context.Context, tx *sql.Tx, owner int64) error {
	if s.db.Dialect != db.Postgres {
		return nil
	}
	var locked int64
	return tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id = $1 FOR UPDATE", owner).Scan(&locked)
}

func (s *server) relocate(ctx context.Context, tx *sql.Tx, owner, id, target int64, name string) (node, error) {
	return s.relocateWithConflict(ctx, tx, owner, id, target, name, "")
}

func (s *server) relocateWithConflict(ctx context.Context, tx *sql.Tx, owner, id, target int64, name, policy string) (node, error) {
	n, err := s.activeNode(ctx, tx, owner, id)
	if err != nil {
		return node{}, err
	}
	parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
	if _, _, err := s.ancestors(ctx, tx, owner, parent); err != nil {
		return node{}, err
	}
	if target < 0 {
		target = parent
	}
	if name == "" {
		name = n.Name
	}
	if target == parent && name == n.Name && policy != "keep_both" {
		return n, nil
	}
	path, prefix, err := s.ancestors(ctx, tx, owner, target)
	if err != nil {
		return node{}, err
	}
	for _, entry := range path {
		if entry.ID == n.ID {
			return node{}, errCycle
		}
	}
	n.Name = name
	name, replace, err := s.resolveConflict(ctx, tx, owner, target, n, policy)
	if err != nil {
		return node{}, err
	}
	rows, err := tx.QueryContext(ctx, s.db.Rebind(subtree+`SELECT suffix FROM subtree
		UNION ALL SELECT st.suffix || '/' || u.name FROM subtree st
		JOIN upload_sessions u ON u.parent_id=st.id
		WHERE u.user_id=? AND u.state='uploading' AND u.expires_at>?`), id, owner, owner, owner, time.Now().UTC())
	if err != nil {
		return node{}, err
	}
	for rows.Next() {
		var suffix string
		if err := rows.Scan(&suffix); err != nil {
			rows.Close()
			return node{}, err
		}
		if err := caption.ValidateStoredPath(prefix + "/" + name + suffix); err != nil {
			rows.Close()
			return node{}, err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return node{}, err
	}
	if err := rows.Close(); err != nil {
		return node{}, err
	}
	var dest *int64
	if target != 0 {
		dest = &target
	}
	if replace != nil {
		if err := s.retireReplacement(ctx, tx, owner, *replace, time.Now().UTC(), true); err != nil {
			return node{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE nodes SET parent_id = ?, name = ?, name_fold = ? WHERE id = ?"),
		dest, name, textfold.FoldName(name), id); err != nil {
		return node{}, err
	}
	if _, err := tx.ExecContext(ctx, s.db.Rebind(subtree+`UPDATE nodes SET caption_rev = caption_rev + 1
		WHERE id IN (SELECT id FROM subtree)`), id, owner, owner); err != nil {
		return node{}, err
	}
	if _, err := s.jobs.EnqueueTx(ctx, tx, captionJob, nil, jobs.Dedupe(captionJob)); err != nil {
		return node{}, err
	}
	return s.activeNode(ctx, tx, owner, id)
}

func relocationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errNameConflict):
		problem(w, http.StatusConflict, "name_conflict", "An item with that name already exists")
	case errors.Is(err, errCycle):
		problem(w, http.StatusConflict, "invalid_move", "Cannot move a directory inside itself")
	case errors.Is(err, caption.ErrPathTooLong):
		problem(w, http.StatusBadRequest, "path_too_long", "Path exceeds the Telegram caption limit")
	default:
		failed(w, r, err)
	}
}

func (s *server) move(w http.ResponseWriter, r *http.Request, u user, _ string) {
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
	target, err := strconv.ParseInt(body.Target, 10, 64)
	if err != nil || target < 0 || len(body.IDs) == 0 || len(body.IDs) > 500 {
		problem(w, http.StatusBadRequest, "invalid_move", "Invalid selection or destination")
		return
	}
	ids := make([]int64, 0, len(body.IDs))
	seen := make(map[int64]bool)
	for _, raw := range body.IDs {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 || seen[id] {
			problem(w, http.StatusBadRequest, "invalid_id", "Invalid or repeated node ID")
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	ctx := r.Context()
	result := batchResult{Nodes: make([]node, 0, len(ids))}
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		for _, id := range ids {
			n, err := s.relocateWithConflict(ctx, tx, owner, id, target, "", body.Conflict)
			if errors.Is(err, errSkipConflict) {
				result.Skipped = append(result.Skipped, strconv.FormatInt(id, 10))
				continue
			}
			if err != nil {
				return err
			}
			result.Nodes = append(result.Nodes, n)
		}
		return nil
	})
	if err != nil {
		relocationError(w, r, err)
		return
	}
	respond(w, http.StatusOK, result)
}
