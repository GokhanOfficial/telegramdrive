package api

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestSearchFilters(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})
		signIn(t, h, "other", "user")
		day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		add := func(name, mime string, size int64, delta time.Duration) int64 {
			return storageNode(t, database, 1, nil, name, "file", mime, size, false, day.Add(delta))
		}
		add("alpha.PDF", "image/jpeg", 10, 0)
		add("Beta.pdf", "", 10, time.Hour)
		add("gamma.pdf", "", 20, 24*time.Hour-time.Microsecond)
		add(".pdf", "", 0, -time.Hour)
		add("clip", "video/mp4", 50, 24*time.Hour)
		add("song.mp3", "", 60, 24*time.Hour)
		add("pic.jpg", "", 70, 24*time.Hour)
		add("pack.zip", "", 80, 24*time.Hour)
		add("test.!_%", "", 90, 24*time.Hour)
		storageNode(t, database, 1, nil, "folder.pdf", "dir", "", 0, false, day)
		storageNode(t, database, 2, nil, "private.pdf", "file", "", 10, false, day)
		trashed := add("deleted.pdf", "", 10, 0)
		phase1SQL(t, database, "UPDATE nodes SET trashed_at = ? WHERE id = ?", day, trashed)

		check := func(query string, total int, next string, names ...string) {
			t.Helper()
			var page struct {
				Items []browseItem
				Total int
				Next  *string `json:"next_cursor"`
			}
			storageGet(t, h, owner, "/api/search?"+query, &page)
			var got []string
			for _, item := range page.Items {
				got = append(got, item.Name)
			}
			if page.Items == nil || !slices.Equal(got, names) || page.Total != total ||
				(page.Next == nil) != (next == "") || (page.Next != nil && *page.Next != next) {
				t.Fatalf("%s: names %v, total %d, next %v", query, got, page.Total, page.Next)
			}
		}
		check("q=+AlPhA+", 1, "", "alpha.PDF")
		check("q=!_%25", 1, "", "test.!_%")
		check("ext=!_%25", 1, "", "test.!_%")
		check("ext=+.PdF+", 3, "", "gamma.pdf", "Beta.pdf", "alpha.PDF")
		check("ext=..pdf", 3, "", "gamma.pdf", "Beta.pdf", "alpha.PDF")
		check("q="+strings.Repeat("ş", 413), 0, "")
		check("kind=photo", 1, "", "pic.jpg")
		check("kind=video", 1, "", "clip")
		check("kind=audio", 1, "", "song.mp3")
		check("kind=archive", 1, "", "pack.zip")
		check("kind=document&sort=name&limit=2", 3, "2", "alpha.PDF", "Beta.pdf")
		check("kind=document&sort=name&limit=2&cursor=2", 3, "", "gamma.pdf")
		check("kind=document&cursor=3", 3, "")
		check("min_size=10&max_size=10", 2, "", "Beta.pdf", "alpha.PDF")
		check("max_size=0", 1, "", ".pdf")
		check("min_size=80&sort=modified_at&dir=asc", 2, "", "pack.zip", "test.!_%")
		check("after=2026-01-02&before=2026-01-02", 4, "", "gamma.pdf", "Beta.pdf", "folder.pdf", "alpha.PDF")
		check("after=2026-01-02T02:00:00%2B01:00&before=2026-01-02T01:00:00Z", 1, "", "Beta.pdf")
		check("q=pdf&kind=document&ext=pdf&min_size=10&max_size=19&after=2026-01-02&before=2026-01-02&sort=name&dir=desc", 2, "", "Beta.pdf", "alpha.PDF")
		check("ext=pdf&sort=size&limit=1", 3, "1", "gamma.pdf")
		check("ext=pdf&sort=size&dir=asc&cursor=1", 3, "", "Beta.pdf", "gamma.pdf")
	})
}

func TestInvalidSearchParameters(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})
		for _, tc := range []struct{ query, code string }{
			{"q=%CC%87", "invalid_search"},
			{"q=+&sort=name", "invalid_search"}, {"q=" + strings.Repeat("x", 414) + "&kind=photo", "invalid_search"},
			{"q=" + strings.Repeat("ş", 414), "invalid_search"},
			{"q=x&limit=0", "invalid_limit"}, {"q=x&limit=501", "invalid_limit"},
			{"q=x&cursor=-1", "invalid_cursor"}, {"q=x&cursor=1000001", "invalid_cursor"},
			{"kind=code", "invalid_kind"}, {"kind=", "invalid_kind"},
			{"ext=", "invalid_ext"}, {"ext=+.+", "invalid_ext"}, {"ext=a+b", "invalid_ext"},
			{"ext=x/y", "invalid_ext"}, {"ext=x%5Cy", "invalid_ext"}, {"ext=" + strings.Repeat("x", 33), "invalid_ext"},
			{"min_size=-1", "invalid_size"}, {"max_size=-1", "invalid_size"}, {"max_size=1.5", "invalid_size"},
			{"min_size=9223372036854775808", "invalid_size"}, {"min_size=3&max_size=2", "invalid_size"},
			{"after=2026-02-29", "invalid_date"}, {"before=bad", "invalid_date"},
			{"after=2026-01-02&before=2026-01-01", "invalid_date"},
			{"after=2026-01-02&before=2026-01-01T23:59:59Z", "invalid_date"},
			{"q=x&sort=other", "invalid_sort"}, {"q=x&dir=other", "invalid_dir"},
		} {
			phase1Request(t, h, owner, "GET", "/api/search?"+tc.query, "", 400, tc.code)
		}
	})
}

func TestSearchUnicodeNames(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := previewAPI(t, database)
		check := func(path string, want ...string) {
			t.Helper()
			var page struct{ Items []node }
			storageGet(t, h, c, path, &page)
			var got []string
			for _, item := range page.Items {
				got = append(got, item.Name)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: got %q, want %q", path, got, want)
			}
		}
		upload := func(name string) string {
			return strings.TrimSuffix(uploadPreviewFile(t, database, h, c, name, "", []byte(name)), "/content")
		}
		path := upload("İstanbul.pdf")
		upload("Invoice.pdf")
		upload("Zebra.pdf")
		check("/api/search?ext=pdf&sort=name", "Invoice.pdf", "İstanbul.pdf", "Zebra.pdf")
		check("/api/nodes/0/children?sort=name", "Invoice.pdf", "İstanbul.pdf", "Zebra.pdf")
		upload("IĞDIR.PDF")
		upload("şırnak.txt")
		upload("ÜLSER.txt")
		check("/api/search?q=istanbul", "İstanbul.pdf")
		check("/api/search?q=iğdır", "IĞDIR.PDF")
		check("/api/search?q=ŞIRNAK", "şırnak.txt")
		check("/api/search?q=invoice", "Invoice.pdf")
		check("/api/search?q=ülser", "ÜLSER.txt")
		phase1Request(t, h, c, "PATCH", path, `{"name":"Özet.İŞ"}`, 200, "")
		check("/api/search?q=istanbul")
		check("/api/search?q=özet&ext=ış", "Özet.İŞ")

		mkdir := func(name string) string {
			res := phase1Request(t, h, c, "POST", "/api/nodes", `{"parent_id":"0","name":"`+name+`"}`, 201, "")
			var folder node
			if err := json.Unmarshal(res.Body.Bytes(), &folder); err != nil {
				t.Fatal(err)
			}
			return folder.ID
		}
		src, dst := mkdir("İşler"), mkdir("Dest")
		phase1Request(t, h, c, "POST", "/api/nodes/copy", `{"ids":["`+src+`"],"target_id":"`+dst+`"}`, 200, "")
		check("/api/search?q=işler", "İşler", "İşler")
	})
}
