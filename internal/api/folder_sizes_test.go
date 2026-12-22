package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

func TestFolderSizes(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		s := &server{db: d, config: &config.Config{}, jobs: jobs.New(d, nil)}
		now := time.Now().UTC()
		phase1SQL(t, d, "INSERT INTO users(username,password_hash,created_at) VALUES ('one','',?),('two','',?)", now, now)
		root := storageNode(t, d, 1, nil, "root", "dir", "", 0, false, now)
		nested := storageNode(t, d, 1, &root, "nested", "dir", "", 0, false, now)
		empty := storageNode(t, d, 1, nil, "empty", "dir", "", 0, false, now)
		file := storageNode(t, d, 1, &nested, "hidden", "file", "", 12, false, now)
		phase1SQL(t, d, "UPDATE nodes SET is_hidden=TRUE,is_archived=TRUE WHERE id=?", file)
		direct := storageNode(t, d, 1, &root, "direct", "file", "", 3, false, now)
		other := storageNode(t, d, 2, nil, "root", "dir", "", 0, false, now)
		storageNode(t, d, 2, &other, "private", "file", "", 99, false, now)

		run := func() {
			t.Helper()
			if err := s.refreshFolderSizes(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
		check := func(owner, id, want int64) time.Time {
			t.Helper()
			n, err := s.activeNode(ctx, d, owner, id)
			if err != nil {
				t.Fatal(err)
			}
			if want < 0 {
				b, _ := json.Marshal(n)
				if !strings.Contains(string(b), `"folder_size":null`) || !strings.Contains(string(b), `"folder_size_at":null`) {
					t.Fatal(string(b))
				}
				return time.Time{}
			}
			if n.Size != 0 || n.FolderSize == nil || *n.FolderSize != want || n.FolderSizeAt == nil {
				t.Fatalf("node %d: want %d bytes, got %+v", id, want, n)
			}
			return *n.FolderSizeAt
		}
		phase1SQL(t, d, "INSERT INTO settings(key,value_json,updated_at) VALUES ('runtime.folder-size-minutes','0',?)", now)
		run()
		check(1, empty, -1)
		phase1SQL(t, d, "DELETE FROM settings WHERE key='runtime.folder-size-minutes'")
		run()
		check(1, empty, 0)
		first := check(1, root, 15)
		check(1, nested, 12)
		check(1, file, -1)
		check(2, other, 99)
		run()
		if !check(1, root, 15).After(first) {
			t.Fatal("unchanged total not reconfirmed")
		}
		var stored int64
		if err := d.QueryRowContext(ctx, d.Rebind("SELECT computed_at FROM folder_stats WHERE node_id=?"), root).Scan(&stored); err != nil || stored != first.UnixMicro() {
			t.Fatalf("unchanged row rewritten: %d, %v", stored, err)
		}
		var used int64
		if err := d.QueryRowContext(ctx, "SELECT SUM(size) FROM nodes WHERE user_id=1").Scan(&used); err != nil || used != 15 {
			t.Fatalf("quota usage %d, %v", used, err)
		}

		missing := storageNode(t, d, 1, nil, "new", "dir", "", 0, false, now)
		page := func(query string) []node {
			t.Helper()
			req := httptest.NewRequest("GET", "/api/nodes/0/children?kind=dir&sort=size&"+query, nil)
			req.SetPathValue("id", "0")
			w := httptest.NewRecorder()
			s.children(w, req, user{ID: "1"}, "")
			var result struct{ Items []node }
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			return result.Items
		}
		if p := page("limit=2"); len(p) != 2 || p[0].Name != "empty" || p[1].Name != "new" || p[1].FolderSize != nil {
			t.Fatalf("zero tie: %+v", p)
		}
		if p := page("limit=2&cursor=2"); len(p) != 1 || p[0].Name != "root" {
			t.Fatalf("second page: %+v", p)
		}
		if p := page("order=desc&limit=1"); len(p) != 1 || p[0].Name != "root" {
			t.Fatalf("descending: %+v", p)
		}

		// A file trashed on its own must not count toward its live parent.
		loose := storageNode(t, d, 1, &root, "loose", "file", "", 7, false, now)
		if err := d.InTx(ctx, func(tx *sql.Tx) error { return s.trashTree(ctx, tx, 1, loose, now) }); err != nil {
			t.Fatal(err)
		}
		phase1SQL(t, d, "UPDATE nodes SET parent_id=? WHERE id=?", empty, nested)
		phase1SQL(t, d, "DELETE FROM nodes WHERE id IN (?,?)", direct, missing)
		check(1, root, 15)
		run()
		check(1, root, 0)
		phase1SQL(t, d, "DELETE FROM nodes WHERE id=?", loose)
		check(1, empty, 12)
		confirmed := check(1, nested, 12)
		if err := d.InTx(ctx, func(tx *sql.Tx) error { return s.trashTree(ctx, tx, 1, nested, now) }); err != nil {
			t.Fatal(err)
		}
		if err := s.writeFolderSizes(ctx, 1, time.Now().UnixMicro(), []*folderTotal{{id: nested}, {id: missing}}); err != nil {
			t.Fatal(err)
		}
		run()
		check(1, empty, 0)
		w := httptest.NewRecorder()
		s.browse("trash")(w, httptest.NewRequest("GET", "/api/trash", nil), user{ID: "1"}, "")
		var trash struct{ Items []node }
		if err := json.Unmarshal(w.Body.Bytes(), &trash); err != nil || len(trash.Items) != 1 || trash.Items[0].FolderSize == nil || *trash.Items[0].FolderSize != 12 || trash.Items[0].FolderSizeAt == nil || !trash.Items[0].FolderSizeAt.Equal(confirmed) {
			t.Fatal(w.Body.String())
		}

		w = httptest.NewRecorder()
		s.restoreNodes(w, httptest.NewRequest("POST", "/api/trash/restore", strings.NewReader(fmt.Sprintf(`{"ids":["%d"]}`, nested))), user{ID: "1"}, "")
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		run()
		check(1, empty, 12)
		if !check(1, nested, 12).After(confirmed) {
			t.Fatal("restored folder not recomputed")
		}
	})
}

func TestFolderSizeAdminOverride(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		const key = "TELEGRAMDRIVE_RUNTIME_FOLDER_SIZE_MINUTES"
		t.Setenv(key, "0")
		t.Setenv("TELEGRAMDRIVE_RUNTIME_TRASH_DAYS", "7")
		load := func() *config.Config {
			cfg, err := config.Load("")
			if err != nil {
				t.Fatal(err)
			}
			return cfg
		}
		cfg := load()
		h, admin := phase1API(t, d, cfg)
		s := &server{db: d, config: cfg}
		check := func(want, def int64) {
			t.Helper()
			interval, err := s.folderSizeInterval(t.Context())
			if err != nil || interval != time.Duration(want)*time.Minute {
				t.Fatalf("scheduler interval %v, %v", interval, err)
			}
			defs, err := s.settings(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range defs {
				switch item.Key {
				case "folder-size-minutes":
					if item.Locked || item.Default != def || item.Value != want {
						t.Fatalf("unexpected folder setting: %+v", item)
					}
				case "trash-days":
					if !item.Locked || item.Value != int64(7) {
						t.Fatalf("unexpected trash setting: %+v", item)
					}
				}
			}
		}
		const path = "/api/admin/settings"
		check(0, 0)
		phase1Request(t, h, admin, "PATCH", path, `{"values":{"trash-days":8}}`, 400, "locked_setting")
		phase1Request(t, h, admin, "PATCH", path, `{"values":{"folder-size-minutes":15}}`, 200, "")
		check(15, 0)
		t.Setenv(key, "45")
		s = &server{db: d, config: load()}
		check(15, 45)
		phase1Request(t, h, admin, "PATCH", path, `{"values":{"folder-size-minutes":0}}`, 200, "")
		check(0, 45)
	})
}
