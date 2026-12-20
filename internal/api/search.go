package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
)

type searchQuery struct {
	where    string
	args     []any
	category string
	order    string
}

var escapeSearch = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func parseSearch(params url.Values) (searchQuery, string) {
	var result searchQuery
	query := strings.TrimSpace(params.Get("q"))
	if utf8.RuneCountInString(query) > 413 {
		return result, "invalid_search"
	}
	if query = textfold.FoldName(query); query != "" {
		result.where += " AND n.name_fold LIKE ? ESCAPE '!'"
		result.args = append(result.args, "%"+escapeSearch.Replace(query)+"%")
	}
	if params.Has("kind") {
		result.category = map[string]string{
			"photo": "photos", "video": "videos", "audio": "audio", "document": "documents", "archive": "archives",
		}[params.Get("kind")]
		if result.category == "" {
			return result, "invalid_kind"
		}
	}
	if result.category != "" || params.Has("ext") || params.Has("min_size") || params.Has("max_size") {
		result.where += " AND n.kind = 'file'"
	}
	if params.Has("ext") {
		ext := textfold.FoldName(strings.TrimLeft(strings.TrimSpace(params.Get("ext")), "."))
		if ext == "" || utf8.RuneCountInString(ext) > 32 || strings.ContainsAny(ext, "/\\") || strings.IndexFunc(ext, unicode.IsSpace) >= 0 {
			return result, "invalid_ext"
		}
		// The first wildcard requires a character before the suffix.
		result.where += " AND n.name_fold LIKE ? ESCAPE '!'"
		result.args = append(result.args, "_%."+escapeSearch.Replace(ext))
	}
	var minimum int64
	if params.Has("min_size") {
		size, err := strconv.ParseInt(params.Get("min_size"), 10, 64)
		if err != nil || size < 0 {
			return result, "invalid_size"
		}
		minimum = size
		result.where += " AND n.size >= ?"
		result.args = append(result.args, size)
	}
	if params.Has("max_size") {
		size, err := strconv.ParseInt(params.Get("max_size"), 10, 64)
		if err != nil || size < minimum {
			return result, "invalid_size"
		}
		result.where += " AND n.size <= ?"
		result.args = append(result.args, size)
	}
	var after time.Time
	if params.Has("after") {
		var err error
		after, err = searchDate(params.Get("after"))
		if err != nil {
			return result, "invalid_date"
		}
		result.where += " AND n.modified_at >= ?"
		result.args = append(result.args, after)
	}
	if params.Has("before") {
		raw := params.Get("before")
		before, err := searchDate(raw)
		if err != nil {
			return result, "invalid_date"
		}
		if len(raw) == len(time.DateOnly) {
			before = before.AddDate(0, 0, 1)
			if params.Has("after") && !after.Before(before) {
				return result, "invalid_date"
			}
			result.where += " AND n.modified_at < ?"
		} else {
			if params.Has("after") && after.After(before) {
				return result, "invalid_date"
			}
			result.where += " AND n.modified_at <= ?"
		}
		result.args = append(result.args, before)
	}
	includeHidden := false
	for _, key := range []string{"starred", "archived", "include_hidden"} {
		if !params.Has(key) {
			continue
		}
		if len(params[key]) != 1 {
			return result, "invalid_query"
		}
		switch params.Get(key) {
		case "false", "0":
			continue
		case "true", "1":
			switch key {
			case "starred":
				result.where += " AND n.is_starred = TRUE"
			case "archived":
				result.where += " AND n.is_archived = TRUE"
			case "include_hidden":
				includeHidden = true
			}
		default:
			return result, "invalid_query"
		}
	}
	if result.where == "" {
		return result, "invalid_search"
	}
	if !includeHidden {
		result.where += " AND n.is_hidden = FALSE"
	}
	column, direction := "n.modified_at", " DESC"
	if params.Has("sort") {
		switch params.Get("sort") {
		case "modified_at":
		case "name":
			column, direction = "n.name_fold", " ASC"
		case "size":
			column = "n.size"
		default:
			return result, "invalid_sort"
		}
	}
	if params.Has("dir") {
		switch params.Get("dir") {
		case "asc":
			direction = " ASC"
		case "desc":
			direction = " DESC"
		default:
			return result, "invalid_dir"
		}
	}
	result.order = column + direction + ", n.id" + direction
	return result, ""
}

func searchDate(raw string) (time.Time, error) {
	if len(raw) == len(time.DateOnly) {
		return time.Parse(time.DateOnly, raw)
	}
	t, err := time.Parse(time.RFC3339, raw)
	return t.UTC(), err
}

func (s *server) serveSearchPage(w http.ResponseWriter, r *http.Request, owner int64, search searchQuery, offset, limit int) {
	ctx := r.Context()
	base := " FROM nodes n WHERE n.user_id = ? AND n.trashed_at IS NULL" + search.where
	args := append([]any{owner}, search.args...)
	order := " ORDER BY " + search.order
	var err error
	var total int
	if search.category == "" {
		err = s.db.QueryRowContext(ctx, s.db.Rebind("SELECT COUNT(*)"+base), args...).Scan(&total)
		base += order + " LIMIT ? OFFSET ?"
		args = append(args, limit, offset)
	} else {
		var ids []any
		ids, total, err = s.storageCategoryPage(ctx, base+order, args, search.category, offset, limit)
		if err != nil {
			failed(w, r, err)
			return
		}
		if len(ids) == 0 {
			respond(w, http.StatusOK, map[string]any{"items": []browseItem{}, "total": total, "next_cursor": nil})
			return
		}
		base += " AND n.id IN (?" + strings.Repeat(", ?", len(ids)-1) + ")" + order
		args = append(args, ids...)
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	items, err := s.locatedSearchItems(ctx, owner, base, args, limit)
	if err != nil {
		failed(w, r, err)
		return
	}
	var next *string
	if total-offset > limit {
		value := strconv.Itoa(offset + limit)
		next = &value
	}
	respond(w, http.StatusOK, map[string]any{"items": items, "total": total, "next_cursor": next})
}

func (s *server) locatedSearchItems(ctx context.Context, owner int64, base string, args []any, limit int) ([]browseItem, error) {
	rows, err := s.db.QueryContext(ctx, s.db.Rebind("SELECT "+s.nodeFields()+base), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]browseItem, 0, limit)
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, browseItem{node: n})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	paths := make(pagePaths)
	for i := range items {
		if err := s.locateBrowseItem(ctx, owner, &items[i], paths); err != nil {
			return nil, err
		}
	}
	return items, nil
}
