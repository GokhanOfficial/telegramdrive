package api

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
)

type browseItem struct {
	node
	ParentPath   string     `json:"parent_path,omitempty"`
	TrashedAt    *time.Time `json:"trashed_at,omitempty"`
	PurgeAt      *time.Time `json:"purge_at,omitempty"`
	OriginalPath string     `json:"original_path,omitempty"`
}

const trashBrowseEntry = "n.trashed_at IS NOT NULL AND (n.trash_root_id IS NULL OR n.trash_root_id = n.id)"

func (s *server) locateBrowseItem(ctx context.Context, owner int64, item *browseItem) error {
	parent, _ := strconv.ParseInt(*item.Parent, 10, 64)
	_, path, err := s.ancestors(ctx, s.db, owner, parent)
	if path == "" {
		path = "/"
	}
	item.ParentPath = path
	return err
}

type extendedNodeRow struct {
	row     *sql.Rows
	trashed **time.Time
}

func (r extendedNodeRow) Scan(fields ...any) error {
	return r.row.Scan(append(fields, r.trashed)...)
}

func (s *server) pathIncludingTrash(ctx context.Context, owner, parent int64) (string, error) {
	path := ""
	for parent > 0 {
		var name string
		var next *int64
		if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT name, parent_id FROM nodes WHERE user_id = ? AND id = ?"),
			owner, parent).Scan(&name, &next); err != nil {
			return "", err
		}
		path = "/" + name + path
		if err := caption.ValidateStoredPath(path); err != nil {
			return "", err
		}
		parent = 0
		if next != nil {
			parent = *next
		}
	}
	return path, nil
}

func (s *server) browse(mode string) sessionHandler {
	return func(w http.ResponseWriter, r *http.Request, auth user, _ string) {
		owner, _ := strconv.ParseInt(auth.ID, 10, 64)
		params := r.URL.Query()
		limit, offset := 200, 0
		if mode == "recent" {
			limit = 100
		}
		var err error
		if raw := params.Get("limit"); raw != "" {
			limit, err = strconv.Atoi(raw)
			if err != nil || limit < 1 || limit > 500 {
				problem(w, http.StatusBadRequest, "invalid_limit", "Invalid page size")
				return
			}
		}
		if raw := params.Get("cursor"); raw != "" {
			offset, err = strconv.Atoi(raw)
			if err != nil || offset < 0 || offset > 1_000_000 {
				problem(w, http.StatusBadRequest, "invalid_cursor", "Invalid page cursor")
				return
			}
		}
		if mode == "search" {
			search, code := parseSearch(params)
			if code != "" {
				problem(w, http.StatusBadRequest, code, "Invalid search parameters")
				return
			}
			s.serveSearchPage(w, r, owner, search, offset, limit)
			return
		}
		base := " FROM nodes n WHERE n.user_id = ?"
		args := []any{owner}
		order := "n.modified_at DESC, n.id DESC"
		switch mode {
		case "trash":
			base += " AND " + trashBrowseEntry
			order = "n.trashed_at DESC, n.id DESC"
		case "hidden":
			base += " AND n.trashed_at IS NULL AND n.is_hidden = TRUE"
		default:
			base += " AND n.trashed_at IS NULL AND n.is_hidden = FALSE"
			switch mode {
			case "starred":
				base += " AND n.is_starred = TRUE"
			case "archived":
				base += " AND n.is_archived = TRUE"
			}
		}
		ctx := r.Context()
		var total int
		if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT COUNT(*)"+base), args...).Scan(&total); err != nil {
			failed(w, r, err)
			return
		}
		rows, err := s.db.QueryContext(ctx, s.db.Rebind("SELECT "+nodeFields+", n.trashed_at"+base+" ORDER BY "+order+" LIMIT ? OFFSET ?"),
			append(args, limit+1, offset)...)
		if err != nil {
			failed(w, r, err)
			return
		}
		defer rows.Close()
		items := make([]browseItem, 0, limit)
		for rows.Next() {
			var item browseItem
			item.node, err = scanNode(extendedNodeRow{rows, &item.TrashedAt})
			if err != nil {
				failed(w, r, err)
				return
			}
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			failed(w, r, err)
			return
		}
		if err := rows.Close(); err != nil {
			failed(w, r, err)
			return
		}
		retention := trashRetention
		if mode == "trash" {
			defs, err := s.settings(ctx)
			if err != nil {
				failed(w, r, err)
				return
			}
			retention = time.Duration(settingValue(defs, "trash-days", int64(30))) * 24 * time.Hour
		}
		var next *string
		if len(items) > limit {
			value := strconv.Itoa(offset + limit)
			next = &value
			items = items[:limit]
		}
		for i := range items {
			item := &items[i]
			if mode == "trash" {
				parent, _ := strconv.ParseInt(*item.Parent, 10, 64)
				path, err := s.pathIncludingTrash(ctx, owner, parent)
				if err != nil {
					failed(w, r, err)
					return
				}
				item.OriginalPath = path + "/" + item.Name
				expiry := item.TrashedAt.Add(retention)
				item.PurgeAt = &expiry
			} else if err := s.locateBrowseItem(ctx, owner, item); err != nil {
				failed(w, r, err)
				return
			}
		}
		respond(w, http.StatusOK, map[string]any{"items": items, "total": total, "next_cursor": next})
	}
}
