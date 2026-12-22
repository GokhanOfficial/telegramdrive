package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
)

type node struct {
	ID           string     `json:"id"`
	UID          string     `json:"uid"`
	Parent       *string    `json:"parent_id"`
	Name         string     `json:"name"`
	Kind         string     `json:"kind"`
	Size         int64      `json:"size"`
	FolderSize   *int64     `json:"folder_size"`
	FolderSizeAt *time.Time `json:"folder_size_at"`
	MIME         string     `json:"mime"`
	Encrypted    bool       `json:"encrypted"`
	IsStarred    bool       `json:"is_starred"`
	IsArchived   bool       `json:"is_archived"`
	IsHidden     bool       `json:"is_hidden"`
	Status       string     `json:"status"`
	PartCount    int        `json:"part_count"`
	Created      time.Time  `json:"created_at"`
	Modified     time.Time  `json:"modified_at"`
	HasSubdirs   bool       `json:"has_subdirs"`
	S3ETag       string     `json:"-"`
	Hash         *string    `json:"content_hash,omitempty"`
}

type pathEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// SQLite only matches partial indexes when the predicate uses the same
// literal as the index definition (0 and FALSE are distinct to the planner).
func (s *server) visiblePredicate() string {
	if s.db.Dialect == db.SQLite {
		return "is_hidden = 0"
	}
	return "is_hidden = FALSE"
}

const folderBytesSQL = `(SELECT total_bytes FROM folder_stats WHERE node_id = n.id)`

func (s *server) nodeFields() string {
	return `n.id, n.uid, n.parent_id, n.name, n.kind, n.size, COALESCE(n.mime, ''),
	n.encrypted, n.is_starred, n.is_archived, n.is_hidden, n.created_at, n.modified_at, n.content_hash, COALESCE(n.s3_etag, ''),
	(SELECT COUNT(*) FROM file_parts p WHERE p.node_id = n.id),
	EXISTS (SELECT 1 FROM file_parts p WHERE p.node_id = n.id AND p.caption_rev_applied < n.caption_rev),
	CASE WHEN n.kind = 'dir' THEN EXISTS (SELECT 1 FROM nodes c
		WHERE c.parent_id = n.id AND c.kind = 'dir' AND c.trashed_at IS NULL AND c.` + s.visiblePredicate() + `) ELSE FALSE END,
	CASE WHEN n.kind = 'dir' THEN ` + folderBytesSQL + ` END,
	CASE WHEN n.kind = 'dir' THEN (SELECT CASE WHEN NOT f.frozen AND r.computed_at > f.computed_at
		THEN r.computed_at ELSE f.computed_at END FROM folder_stats f
		LEFT JOIN folder_size_runs r ON r.user_id = n.user_id WHERE f.node_id = n.id) END`
}

func scanNode(row interface{ Scan(...any) error }) (node, error) {
	var n node
	var id int64
	var parent *int64
	var computedAt *int64
	var pending bool
	err := row.Scan(&id, &n.UID, &parent, &n.Name, &n.Kind, &n.Size, &n.MIME,
		&n.Encrypted, &n.IsStarred, &n.IsArchived, &n.IsHidden, &n.Created, &n.Modified, &n.Hash, &n.S3ETag, &n.PartCount, &pending, &n.HasSubdirs, &n.FolderSize, &computedAt)
	if computedAt != nil {
		at := time.UnixMicro(*computedAt).UTC()
		n.FolderSizeAt = &at
	}
	n.ID = strconv.FormatInt(id, 10)
	parentID := "0"
	if parent != nil {
		parentID = strconv.FormatInt(*parent, 10)
	}
	n.Parent = &parentID
	n.Status = "stored"
	if pending {
		n.Status = "caption_pending"
	}
	return n, err
}

func (s *server) activeNode(ctx context.Context, q queryer, owner, id int64) (node, error) {
	return scanNode(q.QueryRowContext(ctx, s.db.Rebind(`SELECT `+s.nodeFields()+`
		FROM nodes n WHERE n.user_id = ? AND n.id = ? AND n.trashed_at IS NULL`), owner, id))
}

func (s *server) ancestors(ctx context.Context, q queryer, owner, parent int64) ([]pathEntry, string, error) {
	entries := []pathEntry{{ID: "0"}}
	var reversed []pathEntry
	path := ""
	for parent != 0 {
		var ancestor pathEntry
		var next *int64
		ancestor.ID = strconv.FormatInt(parent, 10)
		err := q.QueryRowContext(ctx, s.db.Rebind(`SELECT name, parent_id FROM nodes
			WHERE id = ? AND user_id = ? AND kind = 'dir' AND trashed_at IS NULL`), parent, owner).Scan(&ancestor.Name, &next)
		if err != nil {
			return nil, "", err
		}
		path = "/" + ancestor.Name + path
		if err := caption.ValidateStoredPath(path); err != nil {
			return nil, "", err
		}
		reversed = append(reversed, ancestor)
		parent = 0
		if next != nil {
			parent = *next
		}
	}
	for i := len(reversed) - 1; i >= 0; i-- {
		entries = append(entries, reversed[i])
	}
	return entries, path, nil
}

func (s *server) getNode(w http.ResponseWriter, r *http.Request, u user, _ string) {
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid node ID")
		return
	}
	n := node{ID: "0", Kind: "dir", Status: "stored"}
	path := []pathEntry{}
	ctx := r.Context()
	if id == 0 {
		err = s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT created_at,
			EXISTS (SELECT 1 FROM nodes WHERE user_id = users.id AND parent_id IS NULL AND kind = 'dir' AND trashed_at IS NULL AND `+s.visiblePredicate()+`)
			FROM users WHERE id = ?`), owner).Scan(&n.Created, &n.HasSubdirs)
		n.Modified = n.Created
	} else {
		n, err = s.activeNode(ctx, s.db, owner, id)
		if err == nil {
			parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
			path, _, err = s.ancestors(ctx, s.db, owner, parent)
		}
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, struct {
		node
		Path []pathEntry `json:"path"`
	}{n, path})
}

var errNameConflict = errors.New("name already exists")

func (s *server) mkdir(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		Parent  string `json:"parent_id"`
		Name    string `json:"name"`
		ExistOK bool   `json:"exist_ok"`
	}
	if !decode(w, r, &body) {
		return
	}
	parent, err := strconv.ParseInt(body.Parent, 10, 64)
	if err != nil || parent < 0 || caption.ValidateName(body.Name) != nil {
		problem(w, http.StatusBadRequest, "invalid_path", "Invalid directory name or parent")
		return
	}
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	var n node
	var created bool
	ctx := r.Context()
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.lockTree(ctx, tx, owner); err != nil {
			return err
		}
		n, created, err = s.makeDirectory(ctx, tx, owner, parent, body.Name, body.ExistOK)
		return err
	})
	switch {
	case errors.Is(err, errNameConflict):
		problem(w, http.StatusConflict, "name_conflict", "An item with that name already exists")
	case errors.Is(err, caption.ErrPathTooLong):
		problem(w, http.StatusBadRequest, "path_too_long", "Path exceeds the Telegram caption limit")
	case err != nil:
		failed(w, r, err)
	case created:
		respond(w, http.StatusCreated, n)
	default:
		respond(w, http.StatusOK, n)
	}
}

// makeDirectory runs under the owner's tree lock.
func (s *server) makeDirectory(ctx context.Context, tx *sql.Tx, owner, parent int64, name string, existOK bool) (node, bool, error) {
	_, prefix, err := s.ancestors(ctx, tx, owner, parent)
	if err != nil {
		return node{}, false, err
	}
	if err := caption.ValidatePath(prefix + "/" + name); err != nil {
		return node{}, false, err
	}
	if reserved, err := s.pendingName(ctx, tx, owner, parent, name); err != nil {
		return node{}, false, err
	} else if reserved {
		return node{}, false, errNameConflict
	}
	var parentID *int64
	if parent != 0 {
		parentID = &parent
	}
	raw := make([]byte, 16)
	rand.Read(raw)
	now := time.Now().UTC()
	var id int64
	err = tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO nodes
		(uid, user_id, parent_id, name, name_fold, kind, created_at, modified_at)
		VALUES (?, ?, ?, ?, ?, 'dir', ?, ?) ON CONFLICT DO NOTHING RETURNING id`),
		hex.EncodeToString(raw), owner, parentID, name, textfold.FoldName(name), now, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if !existOK {
			return node{}, false, errNameConflict
		}
		query := `SELECT ` + s.nodeFields() + ` FROM nodes n WHERE n.user_id = ? AND n.name = ? AND n.trashed_at IS NULL AND `
		args := []any{owner, name}
		if parentID == nil {
			query += "n.parent_id IS NULL"
		} else {
			query += "n.parent_id = ?"
			args = append(args, parent)
		}
		n, err := scanNode(tx.QueryRowContext(ctx, s.db.Rebind(query), args...))
		if err == nil && n.Kind != "dir" {
			return node{}, false, errNameConflict
		}
		return n, false, err
	}
	if err != nil {
		return node{}, false, err
	}
	n, err := s.activeNode(ctx, tx, owner, id)
	return n, true, err
}

func (s *server) children(w http.ResponseWriter, r *http.Request, u user, _ string) {
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	parent, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || parent < 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid parent ID")
		return
	}
	ctx := r.Context()
	params := r.URL.Query()
	orderColumns := map[string]string{"": "n.name_fold", "name": "n.name_fold", "modified": "n.modified_at", "size": "n.size"}
	orderColumn, validSort := orderColumns[params.Get("sort")]
	direction := " ASC"
	switch params.Get("order") {
	case "desc":
		direction = " DESC"
	case "", "asc":
	default:
		validSort = false
	}
	limit, offset := 200, 0
	if raw := params.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		validSort = validSort && err == nil && limit > 0 && limit <= 500
	}
	if raw := params.Get("cursor"); raw != "" {
		offset, err = strconv.Atoi(raw)
		validSort = validSort && err == nil && offset >= 0 && offset <= 1_000_000
	}
	kind := params.Get("kind")
	if params.Get("sort") == "size" && kind != "file" {
		orderColumn = "CASE WHEN n.kind = 'dir' THEN COALESCE(" + folderBytesSQL + ", 0) ELSE n.size END"
	}
	if !validSort || (kind != "" && kind != "file" && kind != "dir") {
		problem(w, http.StatusBadRequest, "invalid_query", "Invalid listing parameters")
		return
	}
	if _, _, err := s.ancestors(ctx, s.db, owner, parent); err != nil {
		failed(w, r, err)
		return
	}
	where := " FROM nodes n WHERE n.user_id = ? AND n.trashed_at IS NULL AND n.is_hidden = FALSE"
	args := []any{owner}
	if parent == 0 {
		where += " AND n.parent_id IS NULL"
	} else {
		where += " AND n.parent_id = ?"
		args = append(args, parent)
	}
	if kind != "" {
		where += " AND n.kind = ?"
		args = append(args, kind)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT COUNT(*)"+where), args...).Scan(&total); err != nil {
		failed(w, r, err)
		return
	}
	query := "SELECT " + s.nodeFields() + where + " ORDER BY " + orderColumn + direction + ", n.id" + direction + " LIMIT ? OFFSET ?"
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(query), append(args, limit+1, offset)...)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	items := make([]node, 0, limit)
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			failed(w, r, err)
			return
		}
		items = append(items, n)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	var next *string
	if len(items) > limit {
		cursor := strconv.Itoa(offset + limit)
		next = &cursor
		items = items[:limit]
	}
	respond(w, http.StatusOK, map[string]any{"items": items, "total": total, "next_cursor": next})
}

func (s *server) pendingName(ctx context.Context, tx *sql.Tx, owner, parent int64, name string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM upload_sessions WHERE user_id=?
		AND COALESCE(parent_id,0)=? AND name=? AND state='uploading' AND expires_at > ?)`),
		owner, parent, name, time.Now().UTC()).Scan(&exists)
	return exists, err
}
