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
)

var errCycle = errors.New("cannot move a directory inside itself")

// subtree includes the root and every descendant, including trashed nodes
// whose original paths also change.
const subtree = `WITH RECURSIVE subtree(id, suffix) AS (
	SELECT id, CAST('' AS TEXT) FROM nodes WHERE id = ? AND user_id = ?
	UNION ALL
	SELECT n.id, subtree.suffix || '/' || n.name
	FROM nodes n JOIN subtree ON n.parent_id = subtree.id WHERE n.user_id = ?
) `

func (s *server) lockTree(ctx context.Context, tx *sql.Tx, owner int64) error {
	if s.db.Dialect != db.Postgres {
		return nil
	}
	var locked int64
	return tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id = $1 FOR UPDATE", owner).Scan(&locked)
}

func (s *server) relocate(ctx context.Context, tx *sql.Tx, owner, id, target int64, name string) (node, error) {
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
	if target == parent && name == n.Name {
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
		if err := caption.ValidatePath(prefix + "/" + name + suffix); err != nil {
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
	var conflict bool
	if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM nodes
		WHERE id <> ? AND user_id = ? AND COALESCE(parent_id, 0) = ? AND name = ? AND trashed_at IS NULL)`),
		id, owner, target, name).Scan(&conflict); err != nil {
		return node{}, err
	}
	reserved, err := s.pendingName(ctx, tx, owner, target, name)
	if err != nil {
		return node{}, err
	}
	if conflict || reserved {
		return node{}, errNameConflict
	}
	if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE nodes SET parent_id = ?, name = ? WHERE id = ?"),
		dest, name, id); err != nil {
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

func (s *server) rename(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || caption.ValidateName(body.Name) != nil {
		problem(w, http.StatusBadRequest, "invalid_path", "Invalid node or name")
		return
	}
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	ctx := r.Context()
	var n node
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		var err error
		n, err = s.relocate(ctx, tx, owner, id, -1, body.Name)
		return err
	})
	if err != nil {
		relocationError(w, r, err)
		return
	}
	respond(w, http.StatusOK, n)
}

func (s *server) move(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		IDs    []string `json:"ids"`
		Target string   `json:"target_id"`
	}
	if !decode(w, r, &body) {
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
	items := make([]node, 0, len(ids))
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		for _, id := range ids {
			n, err := s.relocate(ctx, tx, owner, id, target, "")
			if err != nil {
				return err
			}
			items = append(items, n)
		}
		return nil
	})
	if err != nil {
		relocationError(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"nodes": items})
}
