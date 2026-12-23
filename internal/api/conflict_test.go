package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
	"github.com/pressly/goose/v3"
)

type conflictEntry struct {
	Name     string    `json:"name"`
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified_at"`
}

type conflictCheckResult struct {
	Conflicts []conflictEntry `json:"conflicts"`
}

type conflictBatch struct {
	Nodes   []node   `json:"nodes"`
	Skipped []string `json:"skipped"`
}

func checkConflictNames(t *testing.T, h http.Handler, cookie *http.Cookie, parent string, names []string) conflictCheckResult {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"parent_id": parent, "names": names})
	if err != nil {
		t.Fatal(err)
	}
	res := phase1Request(t, h, cookie, "POST", "/api/nodes/check-conflicts", string(payload), http.StatusOK, "")
	var out conflictCheckResult
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatalf("check-conflicts response: %s (%v)", res.Body, err)
	}
	if out.Conflicts == nil {
		t.Fatalf("conflicts must be an empty array, not null: %s", res.Body)
	}
	return out
}

// uploadWithConflict uploads payload under name at the root using the given
// conflict policy and returns the published node.
func uploadWithConflict(t *testing.T, h http.Handler, cookie *http.Cookie, name, conflict string, payload []byte) node {
	t.Helper()
	status := http.StatusCreated
	if len(payload) == 0 {
		status = http.StatusOK
	}
	res := phase1Request(t, h, cookie, "POST", "/api/uploads",
		fmt.Sprintf(`{"parent_id":"0","name":%q,"size":%d,"mtime":1764670000,"conflict":%q}`, name, len(payload), conflict), status, "")
	if len(payload) == 0 {
		var done struct {
			Node node `json:"node"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &done); err != nil || done.Node.ID == "" {
			t.Fatalf("zero-size upload missing node: %s (%v)", res.Body, err)
		}
		return done.Node
	}
	var started struct {
		ID string `json:"upload_id"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &started); err != nil || started.ID == "" {
		t.Fatalf("missing upload ID: %s (%v)", res.Body, err)
	}
	finished := phase1Request(t, h, cookie, "PUT", "/api/uploads/"+started.ID+"/parts/1?offset=0", string(payload), http.StatusOK, "")
	var done struct {
		Node node `json:"node"`
	}
	if err := json.Unmarshal(finished.Body.Bytes(), &done); err != nil || done.Node.ID == "" {
		t.Fatalf("missing file node: %s (%v)", finished.Body, err)
	}
	return done.Node
}

func transferBody(t *testing.T, h http.Handler, cookie *http.Cookie, endpoint string, ids []int64, target int64, conflict string) conflictBatch {
	t.Helper()
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = strconv.Quote(strconv.FormatInt(id, 10))
	}
	body := fmt.Sprintf(`{"ids":[%s],"target_id":%q`, strings.Join(quoted, ","), strconv.FormatInt(target, 10))
	if conflict != "" {
		body += fmt.Sprintf(`,"conflict":%q`, conflict)
	}
	res := phase1Request(t, h, cookie, "POST", "/api/nodes/"+endpoint, body+"}", http.StatusOK, "")
	var batch conflictBatch
	if err := json.Unmarshal(res.Body.Bytes(), &batch); err != nil {
		t.Fatalf("%s response: %s (%v)", endpoint, res.Body, err)
	}
	return batch
}

func conflictNodeRow(t *testing.T, database *db.DB, id int64) (name, fold string, rev int64, parent *int64, trashed, purging bool) {
	t.Helper()
	err := database.QueryRowContext(t.Context(), database.Rebind(
		`SELECT name, name_fold, caption_rev, parent_id, trashed_at IS NOT NULL, purging FROM nodes WHERE id = ?`), id).
		Scan(&name, &fold, &rev, &parent, &trashed, &purging)
	if err != nil {
		t.Fatal(err)
	}
	return
}

// waitPurged verifies a replaced node was trashed with purging set and waits
// for the trash purge job to delete it.
func waitPurged(t *testing.T, database *db.DB, id int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var trashed, purging bool
		err := database.QueryRowContext(t.Context(), database.Rebind(
			`SELECT trashed_at IS NOT NULL, purging FROM nodes WHERE id = ?`), id).Scan(&trashed, &purging)
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if !trashed || !purging {
			t.Fatalf("replaced node %d not trashed+purging: trashed=%v purging=%v", id, trashed, purging)
		}
		if time.Now().After(deadline) {
			t.Fatalf("trash purge job never deleted replaced node %d", id)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestCheckConflicts(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})
		now := time.Now().UTC()
		fileID := storageNode(t, database, 1, nil, "report.pdf", "file", "application/pdf", 512, false, now)
		dirID := storageNode(t, database, 1, nil, "docs", "dir", "", 0, false, now)
		innerID := storageNode(t, database, 1, &dirID, "inner.txt", "file", "text/plain", 7, false, now)
		trashedID := storageNode(t, database, 1, nil, "old.txt", "file", "", 3, false, now)
		phase1SQL(t, database, "UPDATE nodes SET trashed_at = ? WHERE id = ?", now, trashedID)
		signIn(t, h, "other", "user")
		storageNode(t, database, 2, nil, "mine.txt", "file", "", 9, false, now)

		// Matching files and dirs at the root, sorted by name.
		got := checkConflictNames(t, h, owner, "0", []string{"report.pdf", "docs", "absent.txt"})
		if len(got.Conflicts) != 2 {
			t.Fatalf("want 2 conflicts, got %d: %+v", len(got.Conflicts), got.Conflicts)
		}
		if got.Conflicts[0].Name != "docs" || got.Conflicts[0].ID != strconv.FormatInt(dirID, 10) ||
			got.Conflicts[0].Kind != "dir" || got.Conflicts[0].Size != 0 || got.Conflicts[0].Modified.IsZero() {
			t.Fatalf("dir conflict mismatch: %+v", got.Conflicts[0])
		}
		if got.Conflicts[1].Name != "report.pdf" || got.Conflicts[1].ID != strconv.FormatInt(fileID, 10) ||
			got.Conflicts[1].Kind != "file" || got.Conflicts[1].Size != 512 {
			t.Fatalf("file conflict mismatch: %+v", got.Conflicts[1])
		}

		// Matching file inside a subfolder.
		got = checkConflictNames(t, h, owner, strconv.FormatInt(dirID, 10), []string{"inner.txt"})
		if len(got.Conflicts) != 1 || got.Conflicts[0].ID != strconv.FormatInt(innerID, 10) || got.Conflicts[0].Size != 7 {
			t.Fatalf("subfolder conflict mismatch: %+v", got.Conflicts)
		}

		// Trashed and other-user nodes never conflict; absent names return [].
		for _, names := range [][]string{
			{"absent.txt"},
			{"old.txt"},
			{"mine.txt"},
			{"old.txt", "mine.txt", "absent.txt"},
		} {
			if got := checkConflictNames(t, h, owner, "0", names); len(got.Conflicts) != 0 {
				t.Fatalf("names %v: unexpected conflicts %+v", names, got.Conflicts)
			}
		}

		// Invalid and missing parents.
		for _, parent := range []string{"abc", "-1"} {
			phase1Request(t, h, owner, "POST", "/api/nodes/check-conflicts",
				fmt.Sprintf(`{"parent_id":%q,"names":["a.txt"]}`, parent), http.StatusBadRequest, "invalid_id")
		}
		phase1Request(t, h, owner, "POST", "/api/nodes/check-conflicts",
			`{"parent_id":"99999","names":["a.txt"]}`, http.StatusNotFound, "not_found")

		// Name list bounds and validity.
		phase1Request(t, h, owner, "POST", "/api/nodes/check-conflicts",
			`{"parent_id":"0","names":[]}`, http.StatusBadRequest, "invalid_request")
		phase1Request(t, h, owner, "POST", "/api/nodes/check-conflicts",
			`{"parent_id":"0","names":["a/b"]}`, http.StatusBadRequest, "invalid_request")
		tooMany := make([]string, 501)
		for i := range tooMany {
			tooMany[i] = "n" + strconv.Itoa(i)
		}
		payload, err := json.Marshal(map[string]any{"parent_id": "0", "names": tooMany})
		if err != nil {
			t.Fatal(err)
		}
		phase1Request(t, h, owner, "POST", "/api/nodes/check-conflicts", string(payload), http.StatusBadRequest, "invalid_request")
		limit := tooMany[:500]
		payload, err = json.Marshal(map[string]any{"parent_id": "0", "names": limit})
		if err != nil {
			t.Fatal(err)
		}
		phase1Request(t, h, owner, "POST", "/api/nodes/check-conflicts", string(payload), http.StatusOK, "")

		// Mutations require the CSRF header.
		r := httptest.NewRequest(http.MethodPost, "/api/nodes/check-conflicts",
			strings.NewReader(`{"parent_id":"0","names":["report.pdf"]}`))
		r.AddCookie(owner)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"csrf"`) {
			t.Fatalf("missing CSRF: got %d %s", w.Code, w.Body)
		}
	})
}

func TestConflictUpload(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := previewAPI(t, database)
		now := time.Now().UTC()
		original := storageNode(t, database, 1, nil, "report.pdf", "file", "application/pdf", 100, false, now)

		// Default and explicit fail.
		phase1Request(t, h, owner, "POST", "/api/uploads",
			`{"parent_id":"0","name":"report.pdf","size":5,"mtime":1764670000}`, http.StatusConflict, "name_conflict")
		phase1Request(t, h, owner, "POST", "/api/uploads",
			`{"parent_id":"0","name":"report.pdf","size":5,"mtime":1764670000,"conflict":"fail"}`, http.StatusConflict, "name_conflict")

		// Unknown policies are rejected, including skip which uploads do not take.
		for _, policy := range []string{"merge", "skip"} {
			phase1Request(t, h, owner, "POST", "/api/uploads",
				fmt.Sprintf(`{"parent_id":"0","name":"report.pdf","size":5,"mtime":1764670000,"conflict":%q}`, policy),
				http.StatusBadRequest, "invalid_upload")
		}

		// keep_both numbers the copies and leaves the original alone.
		first := uploadWithConflict(t, h, owner, "report.pdf", "keep_both", nil)
		if first.Name != "report (1).pdf" {
			t.Fatalf("first keep_both name = %q", first.Name)
		}
		second := uploadWithConflict(t, h, owner, "report.pdf", "keep_both", nil)
		if second.Name != "report (2).pdf" {
			t.Fatalf("second keep_both name = %q", second.Name)
		}
		for _, n := range []node{first, second} {
			id, err := strconv.ParseInt(n.ID, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			name, fold, _, parent, trashed, _ := conflictNodeRow(t, database, id)
			if name != n.Name || fold != textfold.FoldName(name) || fold == "" || parent != nil || trashed {
				t.Fatalf("keep_both row %d: name=%q fold=%q parent=%v trashed=%v", id, name, fold, parent, trashed)
			}
		}
		if _, _, _, _, trashed, _ := conflictNodeRow(t, database, original); trashed {
			t.Fatal("keep_both trashed the existing file")
		}

		// Dotfiles and extensionless names keep their whole name as the stem.
		for _, tc := range []struct{ existing, want string }{
			{".gitignore", ".gitignore (1)"},
			{"Makefile", "Makefile (1)"},
		} {
			storageNode(t, database, 1, nil, tc.existing, "file", "", 1, false, now)
			got := uploadWithConflict(t, h, owner, tc.existing, "keep_both", nil)
			if got.Name != tc.want {
				t.Fatalf("keep_both %q: got %q, want %q", tc.existing, got.Name, tc.want)
			}
			id, _ := strconv.ParseInt(got.ID, 10, 64)
			_, fold, _, _, _, _ := conflictNodeRow(t, database, id)
			if fold != textfold.FoldName(tc.want) || fold == "" {
				t.Fatalf("keep_both %q: name_fold = %q", tc.existing, fold)
			}
		}

		// replace retires an existing 0-byte file and purges it.
		zero := storageNode(t, database, 1, nil, "zero.bin", "file", "", 0, false, now)
		replaced := uploadWithConflict(t, h, owner, "zero.bin", "replace", nil)
		if replaced.ID == strconv.FormatInt(zero, 10) || replaced.Name != "zero.bin" {
			t.Fatalf("0-byte replace: %+v", replaced)
		}
		waitPurged(t, database, zero)

		// replace retires an existing non-empty file with content.
		big := uploadWithConflict(t, h, owner, "big.pdf", "", []byte("original bytes"))
		bigID, _ := strconv.ParseInt(big.ID, 10, 64)
		newcomer := uploadWithConflict(t, h, owner, "big.pdf", "replace", []byte("replacement bytes"))
		if newcomer.ID == big.ID || newcomer.Name != "big.pdf" || newcomer.Size != int64(len("replacement bytes")) {
			t.Fatalf("non-empty replace: old=%v new=%+v", big, newcomer)
		}
		waitPurged(t, database, bigID)

		// replace refuses to swallow a directory.
		storageNode(t, database, 1, nil, "notes.txt", "dir", "", 0, false, now)
		phase1Request(t, h, owner, "POST", "/api/uploads",
			`{"parent_id":"0","name":"notes.txt","size":0,"mtime":1764670000,"conflict":"replace"}`,
			http.StatusConflict, "name_conflict")
	})
}

func TestConflictMove(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := previewAPI(t, database)
		now := time.Now().UTC()
		src := storageNode(t, database, 1, nil, "src", "dir", "", 0, false, now)
		dst := storageNode(t, database, 1, nil, "dst", "dir", "", 0, false, now)
		addSrc := func(name, kind string) int64 {
			return storageNode(t, database, 1, &src, name, kind, "", 1, false, now)
		}
		addDst := func(name, kind string) int64 {
			return storageNode(t, database, 1, &dst, name, kind, "", 1, false, now)
		}

		// Default and explicit fail.
		a := addSrc("a.txt", "file")
		addDst("a.txt", "file")
		for _, policy := range []string{"", "fail"} {
			body := fmt.Sprintf(`{"ids":[%q],"target_id":%q`, strconv.FormatInt(a, 10), strconv.FormatInt(dst, 10))
			if policy != "" {
				body += fmt.Sprintf(`,"conflict":%q`, policy)
			}
			phase1Request(t, h, owner, "POST", "/api/nodes/move", body+"}", http.StatusConflict, "name_conflict")
		}

		// skip reports the colliding item and still moves the rest.
		b := addSrc("b.txt", "file")
		c := addSrc("c.txt", "file")
		addDst("b.txt", "file")
		batch := transferBody(t, h, owner, "move", []int64{b, c}, dst, "skip")
		if len(batch.Nodes) != 1 || batch.Nodes[0].ID != strconv.FormatInt(c, 10) {
			t.Fatalf("skip: nodes %+v", batch.Nodes)
		}
		if !slices.Equal(batch.Skipped, []string{strconv.FormatInt(b, 10)}) {
			t.Fatalf("skip: skipped %v", batch.Skipped)
		}
		if name, _, _, parent, trashed, _ := conflictNodeRow(t, database, c); name != "c.txt" || parent == nil || *parent != dst || trashed {
			t.Fatalf("skip: moved sibling c: name=%q parent=%v trashed=%v", name, parent, trashed)
		}
		if _, _, _, parent, trashed, _ := conflictNodeRow(t, database, b); parent == nil || *parent != src || trashed {
			t.Fatalf("skip: colliding b left behind: parent=%v trashed=%v", parent, trashed)
		}

		// keep_both renames the moved file, updates name_fold and bumps caption_rev.
		d := addSrc("d.txt", "file")
		addDst("d.txt", "file")
		batch = transferBody(t, h, owner, "move", []int64{d}, dst, "keep_both")
		if len(batch.Nodes) != 1 || batch.Nodes[0].Name != "d (1).txt" {
			t.Fatalf("keep_both: nodes %+v", batch.Nodes)
		}
		name, fold, rev, parent, _, _ := conflictNodeRow(t, database, d)
		if name != "d (1).txt" || fold != textfold.FoldName(name) || rev < 1 || parent == nil || *parent != dst {
			t.Fatalf("keep_both row: name=%q fold=%q rev=%d parent=%v", name, fold, rev, parent)
		}

		// keep_both of a dir renames it and bumps caption_rev for the subtree.
		photos := addSrc("photos", "dir")
		kid := storageNode(t, database, 1, &photos, "kid.txt", "file", "", 4, false, now)
		addDst("photos", "dir")
		batch = transferBody(t, h, owner, "move", []int64{photos}, dst, "keep_both")
		if len(batch.Nodes) != 1 || batch.Nodes[0].Name != "photos (1)" || batch.Nodes[0].ID != strconv.FormatInt(photos, 10) {
			t.Fatalf("keep_both dir: nodes %+v", batch.Nodes)
		}
		if name, fold, _, parent, _, _ := conflictNodeRow(t, database, photos); name != "photos (1)" ||
			fold != textfold.FoldName(name) || parent == nil || *parent != dst {
			t.Fatalf("keep_both dir row: name=%q fold=%q parent=%v", name, fold, parent)
		}
		if _, _, kidRev, kidParent, _, _ := conflictNodeRow(t, database, kid); kidRev < 1 || kidParent == nil || *kidParent != photos {
			t.Fatalf("keep_both dir child: rev=%d parent=%v", kidRev, kidParent)
		}

		// replace retires the destination file and the moved file takes its name.
		e := addSrc("e.txt", "file")
		oldE := addDst("e.txt", "file")
		batch = transferBody(t, h, owner, "move", []int64{e}, dst, "replace")
		if len(batch.Nodes) != 1 || batch.Nodes[0].ID != strconv.FormatInt(e, 10) || batch.Nodes[0].Name != "e.txt" {
			t.Fatalf("replace: nodes %+v", batch.Nodes)
		}
		if name, fold, _, parent, _, _ := conflictNodeRow(t, database, e); name != "e.txt" ||
			fold != textfold.FoldName(name) || parent == nil || *parent != dst {
			t.Fatalf("replace row: name=%q fold=%q parent=%v", name, fold, parent)
		}
		waitPurged(t, database, oldE)

		// An item that already has the place and name replaces nothing.
		for _, id := range []int64{e, photos} {
			_, _, before, _, _, _ := conflictNodeRow(t, database, id)
			batch = transferBody(t, h, owner, "move", []int64{id}, dst, "replace")
			if len(batch.Nodes) != 1 || batch.Nodes[0].ID != strconv.FormatInt(id, 10) {
				t.Fatalf("replace in place: nodes %+v", batch.Nodes)
			}
			if _, _, rev, parent, trashed, purging := conflictNodeRow(t, database, id); rev != before || parent == nil || *parent != dst || trashed || purging {
				t.Fatalf("replace in place changed node %d: rev %d to %d, parent=%v trashed=%v purging=%v", id, before, rev, parent, trashed, purging)
			}
		}

		// replace refuses dir-over-file and file-over-dir.
		sub := addSrc("sub", "dir")
		addDst("sub", "file")
		transferConflict := func(id int64, conflict string, status int, code string) {
			t.Helper()
			phase1Request(t, h, owner, "POST", "/api/nodes/move",
				fmt.Sprintf(`{"ids":[%q],"target_id":%q,"conflict":%q}`, strconv.FormatInt(id, 10), strconv.FormatInt(dst, 10), conflict), status, code)
		}
		transferConflict(sub, "replace", http.StatusConflict, "name_conflict")
		g := addSrc("g", "file")
		addDst("g", "dir")
		transferConflict(g, "replace", http.StatusConflict, "name_conflict")

		// Unknown policy.
		transferConflict(c, "merge", http.StatusBadRequest, "invalid_request")
	})
}

func TestConflictCopy(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := previewAPI(t, database)
		now := time.Now().UTC()
		src := storageNode(t, database, 1, nil, "src", "dir", "", 0, false, now)
		dst := storageNode(t, database, 1, nil, "dst", "dir", "", 0, false, now)
		addSrc := func(name, kind string) int64 {
			return storageNode(t, database, 1, &src, name, kind, "", 0, false, now)
		}
		addDst := func(name, kind string) int64 {
			return storageNode(t, database, 1, &dst, name, kind, "", 0, false, now)
		}

		// Default and explicit fail.
		x := addSrc("x.txt", "file")
		dstX := addDst("x.txt", "file")
		for _, policy := range []string{"", "fail"} {
			body := fmt.Sprintf(`{"ids":[%q],"target_id":%q`, strconv.FormatInt(x, 10), strconv.FormatInt(dst, 10))
			if policy != "" {
				body += fmt.Sprintf(`,"conflict":%q`, policy)
			}
			phase1Request(t, h, owner, "POST", "/api/nodes/copy", body+"}", http.StatusConflict, "name_conflict")
		}

		// Unknown policy.
		phase1Request(t, h, owner, "POST", "/api/nodes/copy",
			fmt.Sprintf(`{"ids":[%q],"target_id":%q,"conflict":"merge"}`, strconv.FormatInt(x, 10), strconv.FormatInt(dst, 10)), http.StatusBadRequest, "invalid_request")

		// skip reports the colliding item and copies the rest.
		y := addSrc("y.txt", "file")
		batch := transferBody(t, h, owner, "copy", []int64{x, y}, dst, "skip")
		if len(batch.Nodes) != 1 || batch.Nodes[0].Name != "y.txt" {
			t.Fatalf("skip: nodes %+v", batch.Nodes)
		}
		if !slices.Equal(batch.Skipped, []string{strconv.FormatInt(x, 10)}) {
			t.Fatalf("skip: skipped %v", batch.Skipped)
		}
		copiedY, err := strconv.ParseInt(batch.Nodes[0].ID, 10, 64)
		if err != nil || copiedY == y {
			t.Fatalf("skip: copy of y shares the source id: %s", batch.Nodes[0].ID)
		}
		if _, _, _, parent, trashed, _ := conflictNodeRow(t, database, copiedY); parent == nil || *parent != dst || trashed {
			t.Fatalf("skip: copied y parent=%v trashed=%v", parent, trashed)
		}

		// keep_both numbers the copy beside the existing file.
		batch = transferBody(t, h, owner, "copy", []int64{x}, dst, "keep_both")
		if len(batch.Nodes) != 1 || batch.Nodes[0].Name != "x (1).txt" {
			t.Fatalf("keep_both: nodes %+v", batch.Nodes)
		}
		copiedX, err := strconv.ParseInt(batch.Nodes[0].ID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if name, fold, _, parent, _, _ := conflictNodeRow(t, database, copiedX); name != "x (1).txt" ||
			fold != textfold.FoldName(name) || fold == "" || parent == nil || *parent != dst {
			t.Fatalf("keep_both row: name=%q fold=%q parent=%v", name, fold, parent)
		}
		if _, _, _, _, trashed, _ := conflictNodeRow(t, database, dstX); trashed {
			t.Fatal("keep_both trashed the existing file")
		}

		// replace retires the destination file and the copy takes its name.
		batch = transferBody(t, h, owner, "copy", []int64{x}, dst, "replace")
		if len(batch.Nodes) != 1 || batch.Nodes[0].Name != "x.txt" {
			t.Fatalf("replace: nodes %+v", batch.Nodes)
		}
		replacement, err := strconv.ParseInt(batch.Nodes[0].ID, 10, 64)
		if err != nil || replacement == dstX || replacement == x {
			t.Fatalf("replace: unexpected new node %s", batch.Nodes[0].ID)
		}
		if name, fold, _, parent, _, _ := conflictNodeRow(t, database, replacement); name != "x.txt" ||
			fold != textfold.FoldName(name) || parent == nil || *parent != dst {
			t.Fatalf("replace row: name=%q fold=%q parent=%v", name, fold, parent)
		}
		waitPurged(t, database, dstX)

		// replace is file-only: a copied dir cannot replace a file or dir.
		sub := addSrc("sub", "dir")
		addDst("sub", "file")
		phase1Request(t, h, owner, "POST", "/api/nodes/copy",
			fmt.Sprintf(`{"ids":[%q],"target_id":%q,"conflict":"replace"}`, strconv.FormatInt(sub, 10), strconv.FormatInt(dst, 10)), http.StatusConflict, "name_conflict")
		sub2 := addSrc("sub2", "dir")
		addDst("sub2", "dir")
		phase1Request(t, h, owner, "POST", "/api/nodes/copy",
			fmt.Sprintf(`{"ids":[%q],"target_id":%q,"conflict":"replace"}`, strconv.FormatInt(sub2, 10), strconv.FormatInt(dst, 10)), http.StatusConflict, "name_conflict")
	})
}

func TestConflictMigrationPurgeReplaced(t *testing.T) {
	dbtest.ForEachDSN(t, func(t *testing.T, driver, dsn string) {
		ctx := t.Context()
		d, err := db.Open(ctx, driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })

		hasColumn := func() bool {
			t.Helper()
			var count int
			query := `SELECT COUNT(*) FROM pragma_table_info('upload_sessions') WHERE name = 'purge_replaced'`
			if d.Dialect == db.Postgres {
				query = `SELECT COUNT(*) FROM information_schema.columns
					WHERE table_schema = current_schema() AND table_name = 'upload_sessions' AND column_name = 'purge_replaced'`
			}
			if err := d.QueryRowContext(ctx, d.Rebind(query)).Scan(&count); err != nil {
				t.Fatal(err)
			}
			return count > 0
		}

		if !hasColumn() {
			t.Fatal("00029 Up: purge_replaced column missing after migration")
		}
		now := time.Now().UTC()
		uid := strings.Repeat("ab", 16)
		if _, err := d.ExecContext(ctx, d.Rebind(
			`INSERT INTO users (username, created_at) VALUES ('purge-check', ?)`), now); err != nil {
			t.Fatal(err)
		}
		if _, err := d.ExecContext(ctx, d.Rebind(`INSERT INTO upload_sessions
			(uid, user_id, name, size, state, created_at, updated_at, expires_at)
			VALUES (?, 1, 'legacy', 0, 'uploading', ?, ?, ?)`), uid, now, now, now); err != nil {
			t.Fatal(err)
		}
		var purge bool
		if err := d.QueryRowContext(ctx, d.Rebind(
			`SELECT purge_replaced FROM upload_sessions WHERE uid = ?`), uid).Scan(&purge); err != nil || purge {
			t.Fatalf("00029 Up: purge_replaced default = %v, error %v", purge, err)
		}

		dialect := goose.DialectSQLite3
		if driver == "postgres" {
			dialect = goose.DialectPostgres
		}
		provider, err := goose.NewProvider(dialect, d.DB, os.DirFS(filepath.Join("..", "db", "migrations", driver)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, 28); err != nil {
			t.Fatal(err)
		}
		if hasColumn() {
			t.Fatal("00029 Down: purge_replaced column still present")
		}

		upgraded, err := db.Open(ctx, driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { upgraded.Close() })
		d = upgraded
		if !hasColumn() {
			t.Fatal("00029 re-Up: purge_replaced column not restored")
		}
		if err := upgraded.QueryRowContext(ctx, upgraded.Rebind(
			`SELECT purge_replaced FROM upload_sessions WHERE uid = ?`), uid).Scan(&purge); err != nil || purge {
			t.Fatalf("00029 re-Up: legacy row purge_replaced = %v, error %v", purge, err)
		}
	})
}
