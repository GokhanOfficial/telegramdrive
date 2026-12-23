package api

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

var storageKinds = [...]string{"photos", "videos", "audio", "documents", "archives", "code", "other"}

// Keep extension and MIME precedence aligned with web/src/lib/fileKind.ts.
// Its code extensions are registered after videos, so .ts maps to code
// unless the file is too large to be source (see tsSourceMaxBytes).
var storageExtensions = func() map[string]string {
	extensions := make(map[string]string)
	for category, list := range map[string]string{
		"photos":    "jpg jpeg png gif webp avif heic heif bmp tiff tif svg raw cr2 nef arw dng ico",
		"videos":    "mp4 mkv mov avi webm m4v wmv flv mpg mpeg m2ts 3gp",
		"audio":     "mp3 flac wav ogg opus m4a aac wma aiff alac",
		"documents": "pdf doc docx odt rtf pages epub xls xlsx ods csv tsv numbers ppt pptx odp key txt md log ini conf cfg srt nfo",
		"archives":  "zip rar 7z tar gz tgz bz2 xz zst lz4 cab",
		"code":      "js ts tsx jsx go rs py rb java kt c h cpp hpp cs php sh json yaml yml toml xml html css sql swift lua",
		"other":     "iso img dmg vhd vhdx qcow2 vmdk apk exe msi deb rpm appimage",
	} {
		for _, ext := range strings.Fields(list) {
			extensions[ext] = category
		}
	}
	return extensions
}()

// tsSourceMaxBytes separates TypeScript from MPEG transport streams, which
// share `.ts` and are both reported as video/mp2t. Matches TS_SOURCE_MAX_BYTES
// in web/src/lib/fileKind.ts.
const tsSourceMaxBytes = 4 << 20

func storageCategoryFor(name, mime string, size int64) string {
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		// JavaScript lowercases İ to i plus a combining dot.
		ext := strings.ToLower(strings.ReplaceAll(name[dot+1:], "İ", "i\u0307"))
		if ext == "ts" && size > tsSourceMaxBytes {
			return "videos"
		}
		if category, ok := storageExtensions[ext]; ok {
			return category
		}
	}
	prefix, _, ok := strings.Cut(mime, "/")
	if ok {
		switch prefix {
		case "image":
			return "photos"
		case "video":
			return "videos"
		case "audio":
			return "audio"
		case "text":
			return "documents"
		}
	}
	return "other"
}

type storageUsage struct {
	Bytes int64 `json:"bytes"`
	Count int64 `json:"count"`
}

func (u *storageUsage) add(size int64) {
	u.Bytes += size
	u.Count++
}

type storageCategory struct {
	Kind string `json:"kind"`
	storageUsage
}

type storageMonth struct {
	Month string `json:"month"`
	storageUsage
}

type storageFolder struct {
	ID        int64  `json:"id,string"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	FileCount int64  `json:"file_count"`
}

type storageSummaryResponse struct {
	GeneratedAt time.Time         `json:"generated_at"`
	UsedBytes   int64             `json:"used_bytes"`
	QuotaBytes  *int64            `json:"quota_bytes"`
	FileCount   int64             `json:"file_count"`
	FolderCount int64             `json:"folder_count"`
	Categories  []storageCategory `json:"categories"`
	Trash       storageUsage      `json:"trash"`
	Encrypted   storageUsage      `json:"encrypted"`
	TopFolders  []storageFolder   `json:"top_folders"`
	Monthly     []storageMonth    `json:"monthly"`
}

// rootDirectories maps each reachable live directory to its root folder. See
// subtree for the CROSS JOIN.
const rootDirectories = `WITH RECURSIVE directories (id, root_id) AS (
	SELECT id, id FROM nodes
	WHERE user_id = ? AND parent_id IS NULL AND kind = 'dir' AND trashed_at IS NULL
	UNION ALL
	SELECT child.id, directories.root_id FROM directories CROSS JOIN nodes child
	WHERE child.parent_id = directories.id AND child.user_id = ? AND child.kind = 'dir' AND child.trashed_at IS NULL
) `

func (s *server) storageSummary(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	now := time.Now().UTC()
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	result := storageSummaryResponse{
		GeneratedAt: now,
		QuotaBytes:  auth.Quota,
		Categories:  make([]storageCategory, len(storageKinds)),
		TopFolders:  []storageFolder{},
		Monthly:     make([]storageMonth, 12),
	}

	categories := make(map[string]*storageUsage, len(storageKinds))
	for i, kind := range storageKinds {
		result.Categories[i].Kind = kind
		categories[kind] = &result.Categories[i].storageUsage
	}

	months := make(map[string]*storageUsage, len(result.Monthly))
	currentMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for i := range result.Monthly {
		row := &result.Monthly[i]
		row.Month = currentMonth.AddDate(0, i-11, 0).Format("2006-01")
		months[row.Month] = &row.storageUsage
	}

	// Trashed files are still scanned so their bytes can be charged to trash.
	rows, err := s.db.QueryContext(r.Context(), s.db.Rebind(rootDirectories+`SELECT n.id, n.parent_id, n.name, n.kind, n.size, COALESCE(n.mime, ''), n.encrypted, n.created_at,
		n.trashed_at IS NOT NULL, (`+trashBrowseEntry+`), directories.root_id
	FROM nodes n LEFT JOIN directories ON directories.id = n.parent_id
	WHERE n.user_id = ?`), owner, owner, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()

	// Accumulate file sizes even if a descendant is read before its folder.
	folderUsage := make(map[int64]storageUsage)
	for rows.Next() {
		var id, size int64
		var parent, root *int64
		var name, kind, mime string
		var created time.Time
		var encrypted, trashed, trashEntry bool
		if err := rows.Scan(&id, &parent, &name, &kind, &size, &mime, &encrypted, &created, &trashed, &trashEntry, &root); err != nil {
			failed(w, r, err)
			return
		}
		result.UsedBytes += size
		if trashed {
			if kind == "file" {
				result.Trash.Bytes += size
			}
			if trashEntry {
				result.Trash.Count++
			}
			continue
		}
		if kind == "dir" {
			result.FolderCount++
			if parent == nil {
				result.TopFolders = append(result.TopFolders, storageFolder{ID: id, Name: name, Path: "/" + name})
			}
			continue
		}
		result.FileCount++
		categories[storageCategoryFor(name, mime, size)].add(size)
		if month := months[created.UTC().Format("2006-01")]; month != nil {
			month.add(size)
		}
		if encrypted {
			result.Encrypted.add(size)
		}
		if root != nil {
			usage := folderUsage[*root]
			usage.add(size)
			folderUsage[*root] = usage
		}
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	for i := range result.TopFolders {
		folder := &result.TopFolders[i]
		usage := folderUsage[folder.ID]
		folder.Bytes, folder.FileCount = usage.Bytes, usage.Count
	}
	sort.Slice(result.TopFolders, func(i, j int) bool {
		a, b := result.TopFolders[i], result.TopFolders[j]
		if a.Bytes != b.Bytes {
			return a.Bytes > b.Bytes
		}
		return a.ID < b.ID
	})
	result.TopFolders = result.TopFolders[:min(8, len(result.TopFolders))]
	respond(w, http.StatusOK, result)
}

func (s *server) storageFiles(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	params := r.URL.Query()
	category := params.Get("category")
	if category != "" && !slices.Contains(storageKinds[:], category) {
		problem(w, http.StatusBadRequest, "invalid_category", "Invalid storage category")
		return
	}
	limit, offset := 25, 0
	var err error
	if raw := params.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			problem(w, http.StatusBadRequest, "invalid_limit", "Invalid page size")
			return
		}
	}
	if raw := params.Get("cursor"); raw != "" {
		offset, err = strconv.Atoi(raw)
		if err != nil || offset < 0 {
			problem(w, http.StatusBadRequest, "invalid_cursor", "Invalid page cursor")
			return
		}
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	search := searchQuery{where: " AND n.kind = 'file'", order: "n.size DESC, n.id DESC", category: category}
	s.serveSearchPage(w, r, owner, search, offset, limit)
}

func (s *server) storageCategoryPage(ctx context.Context, orderedQuery string, args []any, category string, offset, limit int) ([]any, int, error) {
	// Classify a narrow result so only the selected page needs file-part
	// counts and the other LocatedNode fields.
	rows, err := s.db.QueryContext(ctx, s.db.Rebind("SELECT n.id, n.name, COALESCE(n.mime, ''), n.size"+
		orderedQuery), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	ids := make([]any, 0, limit)
	total := 0
	for rows.Next() {
		var id int64
		var name, mime string
		var size int64
		if err := rows.Scan(&id, &name, &mime, &size); err != nil {
			return nil, 0, err
		}
		if storageCategoryFor(name, mime, size) == category {
			if total >= offset && len(ids) < limit {
				ids = append(ids, id)
			}
			total++
		}
	}
	return ids, total, rows.Err()
}
