package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

var errSkipConflict = errors.New("skip conflicting item")

func validConflict(policy string, allowSkip bool) bool {
	switch policy {
	case "", "fail", "replace", "keep_both":
		return true
	default:
		return allowSkip && policy == "skip"
	}
}

type batchResult struct {
	Nodes   []node   `json:"nodes"`
	Skipped []string `json:"skipped,omitempty"`
}

func (s *server) checkConflicts(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	var body struct {
		Parent string   `json:"parent_id"`
		Names  []string `json:"names"`
	}
	if !decodeLimited(w, r, &body, 1<<20) {
		return
	}
	parent, err := strconv.ParseInt(body.Parent, 10, 64)
	if err != nil || parent < 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid parent ID")
		return
	}
	if len(body.Names) < 1 || len(body.Names) > 500 {
		problem(w, http.StatusBadRequest, "invalid_request", "Expected 1 to 500 names")
		return
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	ctx := r.Context()
	if _, _, err := s.ancestors(ctx, s.db, owner, parent); err != nil {
		failed(w, r, err)
		return
	}
	args := []any{owner, parent}
	for _, name := range body.Names {
		if caption.ValidateName(name) != nil {
			problem(w, http.StatusBadRequest, "invalid_request", "Invalid name")
			return
		}
		args = append(args, name)
	}
	placeholders := "?" + strings.Repeat(",?", len(body.Names)-1)
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT name, id, kind, size, modified_at FROM nodes
		WHERE user_id = ? AND COALESCE(parent_id, 0) = ? AND trashed_at IS NULL
		AND name IN (`+placeholders+`) ORDER BY name`), args...)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	type conflict struct {
		Name     string    `json:"name"`
		ID       string    `json:"id"`
		Kind     string    `json:"kind"`
		Size     int64     `json:"size"`
		Modified time.Time `json:"modified_at"`
	}
	conflicts := []conflict{}
	for rows.Next() {
		var c conflict
		if err := rows.Scan(&c.Name, &c.ID, &c.Kind, &c.Size, &c.Modified); err != nil {
			failed(w, r, err)
			return
		}
		conflicts = append(conflicts, c)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"conflicts": conflicts})
}

// Callers hold the owner's tree lock through reservation or publication.
func (s *server) uniqueChildName(ctx context.Context, tx *sql.Tx, owner, parent int64, desiredName string) (string, error) {
	return s.uniqueName(ctx, tx, owner, parent, desiredName, true)
}

func (s *server) uniqueName(ctx context.Context, tx *sql.Tx, owner, parent int64, desired string, file bool) (string, error) {
	_, prefix, err := s.ancestors(ctx, tx, owner, parent)
	if err != nil {
		return "", err
	}
	stem, ext := desired, ""
	if dot := strings.LastIndexByte(desired, '.'); file && dot > 0 && dot < len(desired)-1 {
		stem, ext = desired[:dot], desired[dot:]
	}
	now := time.Now().UTC()
	for i := 0; i <= 1000; i++ {
		name := desired
		if i > 0 {
			name = stem + " (" + strconv.Itoa(i) + ")" + ext
			if len(name) > caption.MaxNameLen {
				return "", caption.ErrPathTooLong
			}
		}
		if err := caption.ValidateName(name); err != nil {
			return "", err
		}
		if err := caption.ValidatePath(prefix + "/" + name); err != nil {
			return "", err
		}
		var taken bool
		err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (
			SELECT 1 FROM nodes WHERE user_id = ? AND COALESCE(parent_id, 0) = ? AND name = ? AND trashed_at IS NULL
			UNION ALL SELECT 1 FROM upload_sessions WHERE user_id = ? AND COALESCE(parent_id, 0) = ?
				AND name = ? AND state = 'uploading' AND expires_at > ?)`),
			owner, parent, name, owner, parent, name, now).Scan(&taken)
		if err != nil {
			return "", err
		}
		if !taken {
			return name, nil
		}
	}
	return "", errNameConflict
}

// resolveConflict returns the destination name and, for replacement, the
// exact file ID to retire when the incoming node is published.
func (s *server) resolveConflict(ctx context.Context, tx *sql.Tx, owner, parent int64, incoming node, policy string) (string, *int64, error) {
	if policy == "keep_both" {
		var name string
		var err error
		if incoming.Kind == "dir" {
			name, err = s.uniqueName(ctx, tx, owner, parent, incoming.Name, false)
		} else {
			name, err = s.uniqueChildName(ctx, tx, owner, parent, incoming.Name)
		}
		return name, nil, err
	}
	reserved, err := s.pendingName(ctx, tx, owner, parent, incoming.Name)
	if err != nil {
		return "", nil, err
	}
	if !reserved {
		var id int64
		var kind string
		err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT id, kind FROM nodes
			WHERE user_id = ? AND COALESCE(parent_id, 0) = ? AND name = ? AND trashed_at IS NULL`),
			owner, parent, incoming.Name).Scan(&id, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			return incoming.Name, nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		if policy == "replace" && incoming.Kind == "file" && kind == "file" && id != nodeID(incoming) {
			return incoming.Name, &id, nil
		}
	}
	if policy == "skip" {
		return "", nil, errSkipConflict
	}
	return "", nil, errNameConflict
}

func (s *server) retireReplacement(ctx context.Context, tx *sql.Tx, owner, id int64, now time.Time, purge bool) error {
	if err := s.trashTree(ctx, tx, owner, id, now); err != nil {
		return err
	}
	if !purge {
		return nil
	}
	if _, err := tx.ExecContext(ctx, s.db.Rebind("UPDATE nodes SET purging = TRUE WHERE user_id = ? AND id = ?"), owner, id); err != nil {
		return err
	}
	_, err := s.jobs.EnqueueTx(ctx, tx, trashPurgeJob, nil, jobs.Dedupe(trashPurgeJob))
	return err
}
