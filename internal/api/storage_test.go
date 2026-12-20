package api

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
)

const storageURL = "/api/me/storage"

func storageGet(t *testing.T, handler http.Handler, cookie *http.Cookie, path string, result any) {
	t.Helper()
	out := phase1Request(t, handler, cookie, "GET", path, "", 200, "")
	if err := json.Unmarshal(out.Body.Bytes(), result); err != nil {
		t.Fatal(err)
	}
}

func storageOtherUser(t *testing.T, h http.Handler, owner *http.Cookie) *http.Cookie {
	t.Helper()
	phase1Request(t, h, owner, "POST", "/api/admin/users",
		`{"username":"other","password":"other-test-password","role":"user"}`, 201, "")
	return phase1Request(t, h, nil, "POST", "/api/auth/login",
		`{"username":"other","password":"other-test-password"}`, 200, "").Result().Cookies()[0]
}

func storageNode(t *testing.T, database *db.DB, owner int, parent *int64, name, kind, mime string, size int64, encrypted bool, created time.Time) int64 {
	t.Helper()
	var uid [16]byte
	rand.Read(uid[:])
	var id int64
	err := database.QueryRowContext(t.Context(), database.Rebind(`INSERT INTO nodes
		(uid, user_id, parent_id, name, name_fold, kind, mime, size, encrypted, created_at, modified_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
		fmt.Sprintf("%x", uid), owner, parent, name, textfold.FoldName(name), kind, mime, size, encrypted, created, created).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type testStorageUsage struct {
	Bytes int64
	Count int64
}

func TestStorageSummary(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})
		other := storageOtherUser(t, h, owner)
		now := time.Now().UTC()
		month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		add := func(parent *int64, name, kind, mime string, size int64, encrypted bool, created time.Time) int64 {
			return storageNode(t, database, 1, parent, name, kind, mime, size, encrypted, created)
		}
		root := add(nil, "Media", "dir", "", 0, false, now)
		nested := add(&root, "Nested", "dir", "", 0, false, now)
		trash := add(&root, "Discarded", "dir", "", 0, false, now)
		discarded := add(&trash, "discarded.jpg", "file", "", 900, true, now)
		oldest := month.AddDate(0, -11, 0)
		add(&nested, "picture.JPEG", "file", "application/zip", 30, true, oldest.In(time.FixedZone("UTC-05", -5*60*60)))
		add(&root, "movie", "file", "video/mp4", 20, false, month.AddDate(0, -1, 0))
		add(nil, "old.go", "file", "text/plain", 10, true, oldest.Add(-time.Hour))
		add(nil, "song.ogg", "file", "video/ogg", 5, false, now)
		for i := range 8 {
			add(nil, fmt.Sprintf("Empty %d", i), "dir", "", 0, false, now)
		}
		phase1Request(t, h, owner, "POST", "/api/nodes/trash", fmt.Sprintf(`{"ids":[%q]}`, strconv.FormatInt(trash, 10)), 204, "")
		// Older trash entries can have no trash_root_id.
		legacy := add(nil, "legacy.txt", "file", "", 1, false, now)
		phase1SQL(t, database, "UPDATE nodes SET trashed_at = ? WHERE id = ?", now, legacy)
		phase1SQL(t, database, "UPDATE users SET quota_bytes = ? WHERE id = ?", 2000, 1)
		storageNode(t, database, 2, nil, "private.png", "file", "", 5000, true, now)

		me := phase1Request(t, h, owner, "GET", "/api/auth/me", "", 200, "")
		var session struct{ User user }
		if err := json.Unmarshal(me.Body.Bytes(), &session); err != nil || session.User.Used != 966 {
			t.Fatalf("session storage including trash = %d, err=%v", session.User.Used, err)
		}
		var got struct {
			GeneratedAt time.Time `json:"generated_at"`
			Used        int64     `json:"used_bytes"`
			Quota       *int64    `json:"quota_bytes"`
			FileCount   int       `json:"file_count"`
			FolderCount int       `json:"folder_count"`
			Trash       testStorageUsage
			Encrypted   testStorageUsage
			Categories  []struct {
				Kind string
				testStorageUsage
			}
			TopFolders []struct {
				ID, Name, Path string
				Bytes          int64
				FileCount      int `json:"file_count"`
			} `json:"top_folders"`
			Monthly []struct {
				Month string
				testStorageUsage
			}
		}
		storageGet(t, h, owner, storageURL, &got)
		if got.GeneratedAt.IsZero() || got.Used != 966 || got.Quota == nil || *got.Quota != 2000 || got.FileCount != 4 || got.FolderCount != 10 ||
			got.Trash != (testStorageUsage{901, 2}) || got.Encrypted != (testStorageUsage{40, 2}) {
			t.Fatalf("summary = %+v (trashed descendant %d)", got, discarded)
		}
		wantCategories := map[string]testStorageUsage{
			"photos": {30, 1}, "videos": {20, 1}, "audio": {5, 1}, "documents": {}, "archives": {}, "code": {10, 1}, "other": {},
		}
		actualCategories := make(map[string]testStorageUsage)
		for _, row := range got.Categories {
			actualCategories[row.Kind] = row.testStorageUsage
		}
		if len(got.Categories) != 7 || !reflect.DeepEqual(actualCategories, wantCategories) {
			t.Fatalf("categories = %+v", got.Categories)
		}
		if len(got.TopFolders) != 8 || got.TopFolders[0].ID != strconv.FormatInt(root, 10) ||
			got.TopFolders[0].Path != "/Media" || got.TopFolders[0].Name != "Media" ||
			got.TopFolders[0].Bytes != 50 || got.TopFolders[0].FileCount != 2 {
			t.Fatalf("top folders = %+v", got.TopFolders)
		}
		for i, folder := range got.TopFolders[1:] {
			if folder.Name != fmt.Sprintf("Empty %d", i) || folder.Bytes != 0 || folder.FileCount != 0 {
				t.Fatalf("order for tied empty folders = %+v", got.TopFolders)
			}
		}
		if len(got.Monthly) != 12 {
			t.Fatalf("monthly = %+v", got.Monthly)
		}
		for i, row := range got.Monthly {
			want := map[int]testStorageUsage{0: {30, 1}, 10: {20, 1}, 11: {5, 1}}[i]
			if row.Month != month.AddDate(0, i-11, 0).Format("2006-01") || row.testStorageUsage != want {
				t.Errorf("month %d = %+v, want %+v", i, row, want)
			}
		}
		var own struct {
			Used  int64  `json:"used_bytes"`
			Quota *int64 `json:"quota_bytes"`
		}
		storageGet(t, h, other, storageURL, &own)
		if own.Used != 5000 || own.Quota != nil {
			t.Fatalf("other summary = %+v", own)
		}
		phase1Request(t, h, nil, "GET", storageURL, "", 401, "unauthenticated")
	})
}

func TestStorageFiles(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})
		other := storageOtherUser(t, h, owner)
		now := time.Now().UTC()
		add := func(parent *int64, name, kind, mime string, size int64) int64 {
			return storageNode(t, database, 1, parent, name, kind, mime, size, false, now)
		}
		root := add(nil, "Library", "dir", "", 0)
		deep := add(&root, "Deep", "dir", "", 0)
		first := add(&deep, "first.JPG", "file", "video/mp4", 100)
		second := add(nil, "second", "file", "image/png", 100)
		add(nil, "huge.img", "file", "image/png", 500)
		trashed := add(nil, "trashed.png", "file", "", 1000)
		phase1Request(t, h, owner, "POST", "/api/nodes/trash", fmt.Sprintf(`{"ids":[%q]}`, strconv.FormatInt(trashed, 10)), 204, "")
		storageNode(t, database, 2, nil, "private.png", "file", "", 2000, false, now)

		var page struct {
			Items []browseItem
			Next  *string `json:"next_cursor"`
			Total int
		}
		url := storageURL + "/files"
		storageGet(t, h, owner, url+"?category=photos&limit=1", &page)
		if page.Total != 2 || page.Next == nil || len(page.Items) != 1 ||
			nodeID(page.Items[0].node) != second || page.Items[0].ParentPath != "/" {
			t.Fatalf("first page = %+v", page)
		}
		storageGet(t, h, owner, url+"?category=photos&limit=1&cursor="+*page.Next, &page)
		if page.Total != 2 || page.Next != nil || len(page.Items) != 1 ||
			nodeID(page.Items[0].node) != first || page.Items[0].ParentPath != "/Library/Deep" ||
			page.Items[0].Status != "stored" || page.Items[0].UID == "" {
			t.Fatalf("second page = %+v", page)
		}
		storageGet(t, h, owner, url, &page)
		if page.Total != 3 || len(page.Items) != 3 || page.Items[0].Name != "huge.img" || page.Next != nil {
			t.Fatalf("unfiltered page = %+v", page)
		}
		storageGet(t, h, owner, url+"?category=archives", &page)
		if page.Total != 0 || page.Items == nil || len(page.Items) != 0 || page.Next != nil {
			t.Fatalf("empty page = %+v", page)
		}
		storageGet(t, h, other, url, &page)
		if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Name != "private.png" {
			t.Fatalf("other page = %+v", page)
		}
		for _, tc := range []struct{ query, code string }{
			{"category=unknown", "invalid_category"}, {"limit=0", "invalid_limit"}, {"limit=201", "invalid_limit"},
			{"limit=1.5", "invalid_limit"}, {"cursor=-1", "invalid_cursor"}, {"cursor=oops", "invalid_cursor"},
		} {
			phase1Request(t, h, owner, "GET", url+"?"+tc.query, "", 400, tc.code)
		}
		phase1Request(t, h, nil, "GET", url, "", 401, "unauthenticated")
	})
}

func TestStorageCategoryParity(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})
		now := time.Now().UTC()
		groups := []struct{ category, extensions string }{
			{"photos", "jpg jpeg png gif webp avif heic heif bmp tiff tif svg raw cr2 nef arw dng ico"},
			{"videos", "mp4 mkv mov avi webm m4v wmv flv mpg mpeg m2ts 3gp"},
			{"audio", "mp3 flac wav ogg opus m4a aac wma aiff alac"},
			{"documents", "pdf doc docx odt rtf pages epub xls xlsx ods csv tsv numbers ppt pptx odp key txt md log ini conf cfg srt nfo"},
			{"archives", "zip rar 7z tar gz tgz bz2 xz zst lz4 cab"},
			{"code", "js ts tsx jsx go rs py rb java kt c h cpp hpp cs php sh json yaml yml toml xml html css sql swift lua"},
			{"other", "iso img dmg vhd vhdx qcow2 vmdk apk exe msi deb rpm appimage"},
		}
		expected := make(map[string]map[string]bool)
		for _, group := range groups {
			want := make(map[string]bool)
			for _, ext := range strings.Fields(group.extensions) {
				name := "known." + strings.ToUpper(ext)
				mime := "image/png"
				if group.category == "photos" {
					mime = "text/plain"
				}
				storageNode(t, database, 1, nil, name, "file", mime, 1, false, now)
				want[name] = true
			}
			for _, tc := range []struct {
				name, mime, category string
				size                 int64
			}{
				{".go", "image/svg+xml", "photos", 1},
				{"turkish.İMG", "image/png", "photos", 1},
				{"video.weird", "video/mp4", "videos", 1},
				{"audio.", "audio/ogg", "audio", 1},
				{"document", "text/plain; charset=utf-8", "documents", 1},
				{"mime-case", "Image/png", "other", 1},
				{"double.txt.GZ", "image/jpeg", "archives", 1},
				{"transport.ts", "video/mp2t", "code", 4 << 20},
				{"recording.TS", "video/mp2t", "videos", 4<<20 + 1},
				{"mime-only-pdf", "application/pdf", "other", 1},
				{"unknown.bin", "", "other", 1},
			} {
				if tc.category == group.category {
					storageNode(t, database, 1, nil, tc.name, "file", tc.mime, tc.size, false, now)
					want[tc.name] = true
				}
			}
			expected[group.category] = want
		}
		for _, group := range groups {
			want := expected[group.category]
			var page struct {
				Items []node
				Total int
			}
			storageGet(t, h, owner, storageURL+"/files?limit=200&category="+group.category, &page)
			got := make(map[string]bool)
			for _, item := range page.Items {
				got[item.Name] = true
			}
			if page.Total != len(want) || !reflect.DeepEqual(got, want) {
				t.Errorf("%s = %v, want %v", group.category, got, want)
			}
		}
	})
}

func TestStorageBandwidthRollsBackOnDailyWriteFailure(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})
		s := server{db: database}
		s.recordBandwidth(t.Context(), 1, 3, 5)
		phase1SQL(t, database, "ALTER TABLE user_bandwidth_daily RENAME TO unavailable_daily")
		s.recordBandwidth(t.Context(), 1, 7, 11)
		phase1SQL(t, database, "ALTER TABLE unavailable_daily RENAME TO user_bandwidth_daily")
		meBandwidth(t, h, owner).check(t, 3, 5)
		var got struct {
			Today bandwidthTotals
		}
		storageGet(t, h, owner, storageURL+"/bandwidth", &got)
		if got.Today != (bandwidthTotals{3, 5}) {
			t.Fatalf("daily bandwidth = %+v", got.Today)
		}
	})
}

func TestStorageBandwidth(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := previewAPI(t, database)
		other := storageOtherUser(t, h, owner)
		now := time.Now().UTC()
		today := now.Format(time.DateOnly)
		// Existing totals can predate the daily migration.
		phase1SQL(t, database, "INSERT INTO user_bandwidth VALUES (1, 100, 200), (2, 800, 900)")
		target := uploadPreviewFile(t, database, h, owner, "small.txt", "", []byte("hello"))
		phase1Request(t, h, owner, "GET", target, "", 200, "")
		for _, ago := range []int{6, 8, 90} {
			phase1SQL(t, database, `INSERT INTO user_bandwidth_daily
				(user_id, day, uploaded_bytes, downloaded_bytes, upload_count, download_count)
				VALUES (1, ?, 10, 20, 2, 3), (2, ?, 30, 40, 1, 1)`,
				now.AddDate(0, 0, -ago).Format(time.DateOnly), now.AddDate(0, 0, -ago).Format(time.DateOnly))
		}
		type day struct {
			Date string
			bandwidthTotals
		}
		type bandwidthResult struct {
			GeneratedAt time.Time `json:"generated_at"`
			Days        int
			Window      struct {
				bandwidthTotals
				Uploads   int `json:"upload_count"`
				Downloads int `json:"download_count"`
			}
			Today   bandwidthTotals
			AllTime bandwidthTotals `json:"all_time"`
			Daily   []day
		}
		url := storageURL + "/bandwidth"
		for _, tc := range []struct {
			query          string
			days, historic int
		}{{"?days=1", 7, 1}, {"", 30, 2}, {"?days=150", 90, 2}} {
			var got bandwidthResult
			storageGet(t, h, owner, url+tc.query, &got)
			if got.GeneratedAt.IsZero() || got.Days != tc.days || len(got.Daily) != tc.days ||
				got.Today != (bandwidthTotals{5, 5}) || got.AllTime != (bandwidthTotals{105, 205}) ||
				got.Window.bandwidthTotals != (bandwidthTotals{int64(5 + 10*tc.historic), int64(5 + 20*tc.historic)}) ||
				got.Window.Uploads != 1+2*tc.historic || got.Window.Downloads != 1+3*tc.historic {
				t.Fatalf("bandwidth for %q = %+v", tc.query, got)
			}
			for i, entry := range got.Daily {
				ago := tc.days - i - 1
				want := bandwidthTotals{}
				if ago == 6 || ago == 8 {
					want = bandwidthTotals{10, 20}
				} else if ago == 0 {
					want = bandwidthTotals{5, 5}
				}
				if entry.Date != now.AddDate(0, 0, -ago).Format(time.DateOnly) || entry.bandwidthTotals != want {
					t.Errorf("day %d = %+v, want %+v", ago, entry, want)
				}
			}
		}
		meBandwidth(t, h, owner).check(t, 105, 205)
		var got bandwidthResult
		storageGet(t, h, other, url+"?days=7", &got)
		if got.Today != (bandwidthTotals{}) || got.AllTime != (bandwidthTotals{800, 900}) ||
			got.Window.bandwidthTotals != (bandwidthTotals{30, 40}) || got.Daily[6].Date != today {
			t.Fatalf("other bandwidth = %+v", got)
		}
		phase1Request(t, h, owner, "GET", url+"?days=7.5", "", 400, "invalid_days")
		phase1Request(t, h, nil, "GET", url, "", 401, "unauthenticated")
	})
}
