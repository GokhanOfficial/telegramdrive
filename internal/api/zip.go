package api

import (
	"archive/zip"
	"context"
	"database/sql"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
)

type zipItem struct {
	ID        int64
	Name      string
	Directory bool
}

func (s *server) zipNodes(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	ctx := r.Context()
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	values := strings.Split(r.URL.Query().Get("ids"), ",")
	if len(values) > 500 {
		problem(w, http.StatusBadRequest, "invalid_selection", "Too many selected items")
		return
	}
	taken := make(map[string]bool)
	var items []zipItem
	for _, raw := range values {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 1 {
			problem(w, http.StatusBadRequest, "invalid_id", "Invalid node ID")
			return
		}
		n, err := s.activeNode(ctx, s.db, owner, id)
		if err != nil {
			failed(w, r, err)
			return
		}
		parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
		if _, _, err := s.ancestors(ctx, s.db, owner, parent); err != nil {
			failed(w, r, err)
			return
		}
		base := n.Name
		for suffix := 2; taken[base]; suffix++ {
			ext := path.Ext(n.Name)
			base = strings.TrimSuffix(n.Name, ext) + " (" + strconv.Itoa(suffix) + ")" + ext
		}
		taken[base] = true
		tree, err := s.zipTree(ctx, owner, id, base)
		if err != nil {
			failed(w, r, err)
			return
		}
		items = append(items, tree...)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="telegramdrive.zip"`)
	if r.Method == http.MethodHead {
		return
	}
	meter := &downloadMeter{ResponseWriter: w}
	defer func() { s.recordBandwidth(ctx, owner, 0, meter.bytes) }()
	output := zip.NewWriter(meter)
	for _, entry := range items {
		if entry.Directory {
			if _, err := output.Create(entry.Name + "/"); err != nil {
				panic(http.ErrAbortHandler)
			}
			continue
		}
		if err := s.zipFile(ctx, owner, entry, output); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if err := output.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func (s *server) zipFile(ctx context.Context, owner int64, entry zipItem, output *zip.Writer) error {
	n, stream, err := s.openDownload(ctx, owner, entry.ID)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err = s.enablePrefetch(ctx, stream); err != nil {
		return err
	}
	header := &zip.FileHeader{Name: entry.Name, Method: zip.Store, Modified: n.Modified}
	part, err := output.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = io.Copy(part, stream)
	return err
}

// liveTree is subtree without the trash. See there for the CROSS JOIN.
const liveTree = `WITH RECURSIVE tree(id, suffix, kind) AS (
	SELECT id, CAST('' AS TEXT), kind FROM nodes WHERE id = ? AND user_id = ? AND trashed_at IS NULL
	UNION ALL
	SELECT n.id, tree.suffix || '/' || n.name, n.kind FROM tree CROSS JOIN nodes n
	WHERE n.parent_id = tree.id AND n.user_id = ? AND n.trashed_at IS NULL
) `

func (s *server) zipTree(ctx context.Context, owner, id int64, root string) ([]zipItem, error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(liveTree+"SELECT id, suffix, kind FROM tree ORDER BY suffix"), id, owner, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []zipItem
	for rows.Next() {
		var entry zipItem
		var suffix, kind string
		if err := rows.Scan(&entry.ID, &suffix, &kind); err != nil {
			return nil, err
		}
		entry.Name = strings.NewReplacer("%", "%25", "\\", "%5C", ":", "%3A").Replace(root + suffix)
		entry.Directory = kind == "dir"
		items = append(items, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, sql.ErrNoRows
	}
	return items, nil
}
