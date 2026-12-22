package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestFlagCollections(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := phase1API(t, database, &config.Config{})
		now := time.Now().UTC()
		add := func(name string) string {
			return strconv.FormatInt(storageNode(t, database, 1, nil, name, "file", "", 0, false, now), 10)
		}
		star, archive, secret := add("star.txt"), add("archive.txt"), add("secret.txt")
		patch := func(id, body string) node {
			t.Helper()
			res := phase1Request(t, h, c, "PATCH", "/api/nodes/"+id, body, 200, "")
			var n node
			if err := json.Unmarshal(res.Body.Bytes(), &n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := patch(star, `{"is_starred":true}`); !n.IsStarred || n.IsArchived || n.IsHidden {
			t.Fatalf("star: %+v", n)
		}
		patch(secret, `{"is_starred":true,"is_hidden":true}`)
		res := phase1Request(t, h, c, "POST", "/api/nodes/flags",
			fmt.Sprintf(`{"ids":[%q,%q],"is_archived":true}`, secret, archive), 200, "")
		var batch struct{ Nodes []node }
		if err := json.Unmarshal(res.Body.Bytes(), &batch); err != nil || len(batch.Nodes) != 2 ||
			batch.Nodes[0].ID != secret || !batch.Nodes[0].IsHidden || !batch.Nodes[0].IsStarred ||
			!batch.Nodes[0].IsArchived || batch.Nodes[1].ID != archive || !batch.Nodes[1].IsArchived {
			t.Fatalf("batch: %s (%v)", res.Body, err)
		}
		check := func(path string, ids ...string) {
			t.Helper()
			var page struct {
				Items []node
				Total int
			}
			storageGet(t, h, c, "/api/"+path, &page)
			var got []string
			for _, n := range page.Items {
				got = append(got, n.ID)
			}
			if !slices.Equal(got, ids) || page.Total != len(ids) {
				t.Fatalf("%s: got %v total %d, want %v", path, got, page.Total, ids)
			}
		}
		check("nodes/0/children", archive, star)
		check("recent", archive, star)
		check("starred", star)
		check("archived", archive)
		check("hidden", secret)
		check("search?q=txt", archive, star)
		check("search?starred=true", star)
		check("search?archived=true", archive)
		check("search?starred=1&archived=1")
		check("search?starred=1&archived=1&include_hidden=true", secret)
		check("search?q=txt&starred=false&archived=0&include_hidden=1", secret, archive, star)
		check("search?q=txt&include_hidden=0", archive, star)
		var hidden node
		storageGet(t, h, c, "/api/nodes/"+secret, &hidden)
		if !hidden.IsHidden {
			t.Fatal("hidden node unavailable by ID")
		}
		patch(secret, `{"is_hidden":false,"is_archived":false}`)
		check("starred", secret, star)
		check("hidden")
		for _, bad := range []string{"starred=yes", "archived=2", "include_hidden=", "starred=true&starred=false"} {
			phase1Request(t, h, c, "GET", "/api/search?q=txt&"+bad, "", 400, "invalid_query")
		}
		for _, query := range []string{"include_hidden=true", "starred=0", "archived=false"} {
			phase1Request(t, h, c, "GET", "/api/search?"+query, "", 400, "invalid_search")
		}
		parent := storageNode(t, database, 1, nil, "folder", "dir", "", 0, false, now)
		child := storageNode(t, database, 1, &parent, "child", "dir", "", 0, false, now)
		res = phase1Request(t, h, c, "POST", "/api/nodes/flags",
			fmt.Sprintf(`{"ids":["%d","%d"],"is_hidden":true}`, parent, child), 200, "")
		if err := json.Unmarshal(res.Body.Bytes(), &batch); err != nil || len(batch.Nodes) != 2 || batch.Nodes[0].HasSubdirs {
			t.Fatalf("parent should have no visible subdirectories: %s (%v)", res.Body, err)
		}
		var root node
		storageGet(t, h, c, "/api/nodes/0", &root)
		if root.HasSubdirs {
			t.Fatal("root should have no visible subdirectories")
		}
		check(fmt.Sprintf("nodes/%d/children", parent))
	})
}

func TestFlagValidationAndRollback(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := phase1API(t, database, &config.Config{})
		signIn(t, h, "other", "user")
		now := time.Now().UTC()
		id := storageNode(t, database, 1, nil, "original", "file", "", 0, false, now)
		other := storageNode(t, database, 2, nil, "foreign", "file", "", 0, false, now)
		trash := storageNode(t, database, 1, nil, "trashed", "file", "", 0, false, now)
		phase1SQL(t, database, "UPDATE nodes SET trashed_at = ? WHERE id = ?", now, trash)
		storageNode(t, database, 1, nil, "taken", "dir", "", 0, false, now)
		path := fmt.Sprintf("/api/nodes/%d", id)
		const batch = "/api/nodes/flags"
		for method, endpoint := range map[string]string{"PATCH": path, "POST": batch} {
			r := httptest.NewRequest(method, endpoint, strings.NewReader(`{"is_hidden":true}`))
			r.AddCookie(c)
			s3Expect(t, h, r, 403)
		}
		phase1Request(t, h, c, "PATCH", path, `{}`, 400, "invalid_request")
		phase1Request(t, h, c, "PATCH", path, `{"name":"","is_hidden":true}`, 400, "invalid_path")
		phase1Request(t, h, c, "PATCH", path, `{"name":"taken","is_hidden":true}`, 409, "name_conflict")
		phase1Request(t, h, c, "POST", batch, `{"ids":[],"is_hidden":true}`, 400, "invalid_selection")
		phase1Request(t, h, c, "POST", batch, `{"ids":["1"]}`, 400, "invalid_request")
		phase1Request(t, h, c, "POST", batch, `{"ids":["1","1"],"is_hidden":true}`, 400, "invalid_id")
		for _, bad := range []int64{99999, other, trash} {
			phase1Request(t, h, c, "PATCH", fmt.Sprintf("/api/nodes/%d", bad), `{"is_hidden":true}`, 404, "not_found")
			phase1Request(t, h, c, "POST", batch, fmt.Sprintf(`{"ids":["%d","%d"],"is_hidden":true}`, id, bad), 404, "not_found")
		}
		var changed int
		if err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM nodes WHERE is_hidden OR caption_rev <> 0").Scan(&changed); err != nil || changed != 0 {
			t.Fatalf("failed updates changed %d nodes (%v)", changed, err)
		}
	})
}

func TestFlagCaptionSyncAndEdit(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := previewAPI(t, database)
		path := strings.TrimSuffix(uploadPreviewFile(t, database, h, c, "draft.md", "", []byte("first")), "/content")
		var n node
		storageGet(t, h, c, path, &n)
		revision := func() int {
			t.Helper()
			var rev int
			if err := database.QueryRowContext(t.Context(), database.Rebind("SELECT caption_rev FROM nodes WHERE id = ?"), nodeID(n)).Scan(&rev); err != nil {
				t.Fatal(err)
			}
			return rev
		}
		before := revision()
		phase1Request(t, h, c, "PATCH", path, `{"name":"report.md","is_starred":true}`, 200, "")
		phase1Request(t, h, c, "PATCH", path, `{"is_starred":true}`, 200, "")
		if got := revision(); got != before+1 {
			t.Fatalf("rename + flags and no-op: revision %d, want %d", got, before+1)
		}
		phase1Request(t, h, c, "POST", "/api/nodes/flags", fmt.Sprintf(`{"ids":[%q],"is_archived":true,"is_hidden":true}`, n.ID), 200, "")
		if got := revision(); got != before+2 {
			t.Fatalf("batch: revision %d, want %d", got, before+2)
		}
		checkCaption := func() {
			t.Helper()
			var result struct{ Parts []telegramPart }
			storageGet(t, h, c, path+"/telegram", &result)
			if len(result.Parts) != 1 {
				t.Fatalf("got %d parts", len(result.Parts))
			}
			meta, err := caption.Parse(result.Parts[0].Caption, nil)
			if err != nil || meta.Path != "/report.md" || !meta.Starred || !meta.Archived || !meta.Hidden {
				t.Fatalf("flags missing from Telegram: %+v, %v", meta, err)
			}
		}
		waitForVaultRotationTest(t, database, "sync flags", "SELECT caption_rev_applied = caption_rev FROM file_parts JOIN nodes ON node_id = nodes.id")
		checkCaption()
		for _, content := range []string{"edited", ""} {
			res := phase1Request(t, h, c, "PUT", path+"/content", content, 200, "")
			var saved node
			if err := json.Unmarshal(res.Body.Bytes(), &saved); err != nil || saved.ID == n.ID || !saved.IsHidden || !saved.IsArchived || !saved.IsStarred {
				t.Fatalf("replacement lost flags: %s (%v)", res.Body, err)
			}
			n = saved
			path = "/api/nodes/" + n.ID
			if content != "" {
				checkCaption()
			}
		}
	})
}
