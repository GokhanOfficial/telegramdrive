package api

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

type flagPatch struct {
	Starred  *bool `json:"is_starred"`
	Archived *bool `json:"is_archived"`
	Hidden   *bool `json:"is_hidden"`
}

func (p flagPatch) empty() bool {
	return p.Starred == nil && p.Archived == nil && p.Hidden == nil
}

func (s *server) patchNode(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		Name *string `json:"name"`
		flagPatch
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Name == nil && body.empty() {
		problem(w, http.StatusBadRequest, "invalid_request", "Provide a name or at least one flag")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || (body.Name != nil && caption.ValidateName(*body.Name) != nil) {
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
		if !body.empty() {
			items, err := s.applyFlags(ctx, tx, owner, []int64{id}, body.flagPatch, body.Name)
			if err != nil {
				return err
			}
			n = items[0]
		}
		if body.Name == nil {
			return nil
		}
		var err error
		n, err = s.relocate(ctx, tx, owner, id, -1, *body.Name)
		return err
	})
	if err != nil {
		relocationError(w, r, err)
		return
	}
	respond(w, http.StatusOK, n)
}

func (s *server) setNodeFlags(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		selection
		flagPatch
	}
	if !decode(w, r, &body) {
		return
	}
	ids, ok := body.parseIDs(w)
	if !ok {
		return
	}
	if body.empty() {
		problem(w, http.StatusBadRequest, "invalid_request", "Provide at least one flag")
		return
	}
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	ctx := r.Context()
	var items []node
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		var err error
		items, err = s.applyFlags(ctx, tx, owner, ids, body.flagPatch, nil)
		return err
	})
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"nodes": items})
}

// applyFlags runs under the owner's tree lock. An actual rename already
// schedules caption sync and increments the revision in relocate.
func (s *server) applyFlags(ctx context.Context, tx *sql.Tx, owner int64, ids []int64, p flagPatch, rename *string) ([]node, error) {
	selection := "user_id = ? AND trashed_at IS NULL AND id IN (?" + strings.Repeat(", ?", len(ids)-1) + ")"
	args := []any{owner}
	positions := make(map[int64]int, len(ids))
	for i, id := range ids {
		args = append(args, id)
		positions[id] = i
	}
	update := `UPDATE nodes SET is_starred = COALESCE(?, is_starred), is_archived = COALESCE(?, is_archived),
		is_hidden = COALESCE(?, is_hidden),
		caption_rev = caption_rev + CASE WHEN kind = 'file' AND name = COALESCE(?, name) THEN 1 ELSE 0 END
		WHERE (is_starred <> COALESCE(?, is_starred) OR is_archived <> COALESCE(?, is_archived)
			OR is_hidden <> COALESCE(?, is_hidden)) AND ` + selection + " RETURNING kind, name"
	values := []any{p.Starred, p.Archived, p.Hidden, rename, p.Starred, p.Archived, p.Hidden}
	changed, err := tx.QueryContext(ctx, s.db.Rebind(update), append(values, args...)...)
	if err != nil {
		return nil, err
	}
	defer changed.Close()
	syncNeeded := false
	for changed.Next() {
		var kind, name string
		if err := changed.Scan(&kind, &name); err != nil {
			return nil, err
		}
		if kind == "file" && (rename == nil || name == *rename) {
			syncNeeded = true
		}
	}
	if err := changed.Err(); err != nil {
		return nil, err
	}

	// Read after all writes so a selected parent's has_subdirs reflects
	// visibility changes to any selected children. Missing IDs abort the tx.
	rows, err := tx.QueryContext(ctx, s.db.Rebind("SELECT "+s.nodeFields()+" FROM nodes n WHERE "+selection), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]node, len(ids))
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		items[positions[nodeID(n)]] = n
		delete(positions, nodeID(n))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(positions) != 0 {
		return nil, sql.ErrNoRows
	}
	if syncNeeded {
		if _, err := s.jobs.EnqueueTx(ctx, tx, captionJob, nil, jobs.Dedupe(captionJob)); err != nil {
			return nil, err
		}
	}
	return items, nil
}
