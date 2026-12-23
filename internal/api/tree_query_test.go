package api

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// Without statistics SQLite may read every node of the user for each item of
// a tree. The recursive step must look children up by their parent.
func TestTreeQueriesSeekChildrenByParent(t *testing.T) {
	database, err := db.Open(t.Context(), "sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	for _, tc := range []struct {
		name, query string
		args        int
	}{
		{"subtree", subtree + "SELECT id FROM subtree", 3},
		{"subtree in UPDATE", subtree + "UPDATE nodes SET caption_rev = caption_rev + 1 WHERE id IN (SELECT id FROM subtree)", 3},
		{"live tree", liveTree + "SELECT id FROM tree", 3},
		{"root directories", rootDirectories + "SELECT id FROM directories", 2},
		{"storage by folders", rootDirectories + "SELECT n.id FROM nodes n LEFT JOIN directories ON directories.id = n.parent_id", 2},
	} {
		rows, err := database.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.query, []any{1, 1, 1}[:tc.args]...)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		var plan []string
		parents := make(map[int]string)
		seeks := false
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			parents[id] = detail
			plan = append(plan, detail)
			if parents[parent] == "RECURSIVE STEP" && strings.HasPrefix(detail, "SEARCH") && strings.Contains(detail, "parent_id=?") {
				seeks = true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if !seeks {
			t.Errorf("%s does not look children up by parent:\n%s", tc.name, strings.Join(plan, "\n"))
		}
	}
}
