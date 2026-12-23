package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func (d *maintenanceDrive) post(handler func(http.ResponseWriter, *http.Request, user, string), id int64) int {
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"ids":["%d"]}`, id))), user{ID: "1"}, "")
	return w.Code
}

// expired puts a node in the trash long enough ago for the next purge.
func (d *maintenanceDrive) expired(id int64) {
	d.t.Helper()
	correctnessSQL(d.t, d.server, "UPDATE nodes SET trashed_at = ?, trash_root_id = id WHERE id = ?", time.Now().UTC().AddDate(0, 0, -40), id)
}

func (d *maintenanceDrive) live(id int64) bool {
	return d.queryInt("SELECT COUNT(*) FROM nodes WHERE id = ? AND trashed_at IS NULL", id) == 1
}

// blockedBy waits for a PostgreSQL session that waits for a lock of pid.
func blockedBy(t *testing.T, database *db.DB, pid int) int {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var waiting int
		err := database.QueryRowContext(t.Context(), "SELECT COALESCE(MIN(pid), 0) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", pid).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting != 0 {
			return waiting
		}
	}
	t.Fatal("no session waits for the lock")
	return 0
}

// holdTx runs query in a transaction that stays open until release.
func holdTx(t *testing.T, database *db.DB, query string, args ...any) (pid int, release func()) {
	t.Helper()
	tx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if err := tx.QueryRow("SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
	return pid, func() {
		t.Helper()
		if err := tx.Commit(); err != nil && err != sql.ErrTxDone {
			t.Fatal(err)
		}
	}
}

func skipSQLite(t *testing.T, database *db.DB) {
	t.Helper()
	if database.Dialect != db.Postgres {
		t.Skip("SQLite has a single writer, so these transactions cannot overlap")
	}
}

// The retention run marks an old file while its owner restores it. Whichever
// comes first, the file must not end up live and marked for deletion.
func TestRetentionDuringRestoreKeepsLiveFile(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		skipSQLite(t, database)
		d := newMaintenanceDrive(t, database)
		file, other := d.file(1, nil, 100), d.file(1, nil, 100)
		ref := d.refs(file)[0]
		d.expired(file)
		d.expired(other)
		// Stop the retention run halfway: file is marked, other is locked.
		pid, release := holdTx(t, database, "SELECT id FROM nodes WHERE id = $1 FOR UPDATE", other)
		purged := make(chan error, 1)
		go func() { purged <- d.purgeTrash(context.Background(), nil) }()
		purger := blockedBy(t, database, pid)
		restored := make(chan int, 1)
		go func() { restored <- d.post(d.restoreNodes, file) }()
		blockedBy(t, database, purger)
		release()
		code := <-restored
		if err := <-purged; err != nil {
			t.Fatal(err)
		}
		if err := d.purgeTrash(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if code != http.StatusConflict && code != http.StatusNotFound {
			t.Fatalf("restore answered %d after the file was marked; file stored = %t, message exists = %t", code, d.stored(file), d.exists(ref))
		}
		if d.stored(file) || d.exists(ref) {
			t.Fatal("refused restore, but the file was not purged")
		}
	})
}

// The restore must notice a mark it waited for, whoever sets it.
func TestRestoreRechecksPurgeMark(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		skipSQLite(t, database)
		d := newMaintenanceDrive(t, database)
		file := d.file(1, nil, 100)
		d.expired(file)
		pid, release := holdTx(t, database, "UPDATE nodes SET purging = TRUE WHERE id = $1", file)
		restored := make(chan int, 1)
		go func() { restored <- d.post(d.restoreNodes, file) }()
		blockedBy(t, database, pid)
		release()
		if code := <-restored; code != http.StatusConflict || d.live(file) {
			t.Fatalf("restore of a marked file = %d, live = %t", code, d.live(file))
		}
	})
}

// The reverse order: messages are already being deleted when the restore comes.
func TestRestoreDuringPurgeIsRefused(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		d := newMaintenanceDrive(t, database)
		root := d.node(1, nil, "dir")
		file := d.file(1, &root, 100)
		if code := d.post(d.trashNodes, root); code != http.StatusNoContent {
			t.Fatal(code)
		}
		correctnessSQL(t, d.server, "UPDATE nodes SET trashed_at = ?", time.Now().UTC().AddDate(0, 0, -40))
		var code int
		d.fault.setFault(func(tg.AccountID, int64) error {
			code = d.post(d.restoreNodes, root)
			return nil
		})
		if err := d.purgeTrash(t.Context(), nil); err != nil || code != http.StatusConflict {
			t.Fatalf("purge = %v, restore during it = %d", err, code)
		}
		if d.stored(root) || d.stored(file) {
			t.Fatal("purge did not finish")
		}
	})
}

func TestPurgeRefusesLiveNodes(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := newMaintenanceDrive(t, database)
		// Older versions could leave a restored node marked.
		file := d.file(1, nil, 100)
		ref := d.refs(file)[0]
		correctnessSQL(t, d.server, "UPDATE nodes SET purging = TRUE WHERE id = ?", file)
		if err := d.purgeTrash(ctx, nil); err != nil || !d.live(file) || !d.exists(ref) {
			t.Fatalf("run = %v, live file kept = %t, its message kept = %t", err, d.stored(file), d.exists(ref))
		}
		// The stale mark must not cut its next stay in the trash short.
		if code := d.post(d.trashNodes, file); code != http.StatusNoContent {
			t.Fatal(code)
		}
		if err := d.purgeTrash(ctx, nil); err != nil || !d.exists(ref) {
			t.Fatalf("run = %v, message of the trashed file kept = %t", err, d.exists(ref))
		}
		if code := d.post(d.restoreNodes, file); code != http.StatusOK || !d.live(file) {
			t.Fatalf("restore = %d", code)
		}

		root := d.node(1, nil, "dir")
		inner, sibling := d.file(1, &root, 100), d.file(1, &root, 100)
		refs := []tg.MessageRef{d.refs(inner)[0], d.refs(sibling)[0]}
		d.trash(root)
		correctnessSQL(t, d.server, "UPDATE nodes SET trashed_at = NULL, trash_root_id = NULL WHERE id = ?", inner)
		if err := d.purgeTrash(ctx, nil); err == nil || !d.stored(root) || !d.live(inner) || !d.exists(refs[0]) || !d.exists(refs[1]) {
			t.Fatalf("purge of a folder with a live file = %v, file kept = %t", err, d.stored(inner))
		}
	})
}
