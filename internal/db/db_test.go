package db_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestMigrateIsIdempotent(t *testing.T) {
	dbtest.ForEachDSN(t, func(t *testing.T, driver, dsn string) {
		ctx := context.Background()
		for i := range 2 {
			d, err := db.Open(ctx, driver, dsn)
			if err != nil {
				t.Fatalf("open #%d: %v", i+1, err)
			}
			var n int
			if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM nodes`).Scan(&n); err != nil {
				t.Fatalf("schema missing after open #%d: %v", i+1, err)
			}
			if err := d.Close(); err != nil {
				t.Fatalf("close #%d: %v", i+1, err)
			}
		}
	})
}

func TestOpenRejectsUnknownDriver(t *testing.T) {
	if _, err := db.Open(context.Background(), "mysql", "whatever"); err == nil {
		t.Fatal("expected error for unknown driver")
	}
}

func TestRebind(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		q := "a=? and b=? and c='?'"
		got := d.Rebind(q)
		want := q
		if d.Dialect == db.Postgres {
			want = "a=$1 and b=$2 and c='?'"
		}
		if got != want {
			t.Fatalf("Rebind(%q) = %q, want %q", q, got, want)
		}
	})
}

// insertUser creates a user and returns its id.
func insertUser(t *testing.T, d *db.DB, username string) int64 {
	t.Helper()
	var id int64
	err := d.QueryRowContext(context.Background(), d.Rebind(
		`INSERT INTO users (username, role, created_at) VALUES (?, 'user', ?) RETURNING id`),
		username, time.Now().UTC()).Scan(&id)
	if err != nil {
		t.Fatalf("insert user %s: %v", username, err)
	}
	return id
}

var uidSeq int

func nextUID() string {
	uidSeq++
	return fmt.Sprintf("%032x", uidSeq)
}

func insertDir(d *db.DB, userID int64, parentID *int64, name string) (int64, error) {
	var id int64
	now := time.Now().UTC()
	err := d.QueryRowContext(context.Background(), d.Rebind(
		`INSERT INTO nodes (uid, user_id, parent_id, name, kind, created_at, modified_at)
		 VALUES (?, ?, ?, ?, 'dir', ?, ?) RETURNING id`),
		nextUID(), userID, parentID, name, now, now).Scan(&id)
	return id, err
}

// wantViolation fails the test unless err reports a constraint violation of
// the given kind ("unique", "check", "foreign key"). Both SQLite and
// PostgreSQL name the constraint kind in their messages.
func wantViolation(t *testing.T, err error, kind, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: accepted, want %s violation", what, kind)
	}
	if !strings.Contains(strings.ToLower(err.Error()), kind) {
		t.Fatalf("%s: got %v, want %s violation", what, err, kind)
	}
}

func TestSiblingNameUniqueIgnoresTrash(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		u1 := insertUser(t, d, "alice")
		u2 := insertUser(t, d, "bob")

		// Root level (parent_id IS NULL).
		first, err := insertDir(d, u1, nil, "a")
		if err != nil {
			t.Fatalf("first root a: %v", err)
		}
		_, err = insertDir(d, u1, nil, "a")
		wantViolation(t, err, "unique", "duplicate root name for same user")
		if _, err := d.ExecContext(ctx, d.Rebind(`UPDATE nodes SET trashed_at = ? WHERE id = ?`),
			time.Now().UTC(), first); err != nil {
			t.Fatalf("trash: %v", err)
		}
		if _, err := insertDir(d, u1, nil, "a"); err != nil {
			t.Fatalf("root a after trashing first: %v", err)
		}
		if _, err := insertDir(d, u2, nil, "a"); err != nil {
			t.Fatalf("root a for another user: %v", err)
		}

		// Nested level (parent_id set).
		parent, err := insertDir(d, u1, nil, "p")
		if err != nil {
			t.Fatalf("parent: %v", err)
		}
		child, err := insertDir(d, u1, &parent, "c")
		if err != nil {
			t.Fatalf("child c: %v", err)
		}
		_, err = insertDir(d, u1, &parent, "c")
		wantViolation(t, err, "unique", "duplicate child name")
		if _, err := d.ExecContext(ctx, d.Rebind(`UPDATE nodes SET trashed_at = ? WHERE id = ?`),
			time.Now().UTC(), child); err != nil {
			t.Fatalf("trash child: %v", err)
		}
		if _, err := insertDir(d, u1, &parent, "c"); err != nil {
			t.Fatalf("child c after trashing first: %v", err)
		}
	})
}

func TestNodeUIDMustBe32LowerHex(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		u := insertUser(t, d, "alice")
		now := time.Now().UTC()
		for _, uid := range []string{"abc", "0123456789ABCDEF0123456789abcdef", "0123456789abcdef0123456789abcdeg"} {
			_, err := d.ExecContext(context.Background(), d.Rebind(
				`INSERT INTO nodes (uid, user_id, name, kind, created_at, modified_at) VALUES (?, ?, 'x', 'dir', ?, ?)`),
				uid, u, now, now)
			wantViolation(t, err, "check", "uid "+uid)
		}
	})
}

func TestForeignKeysEnforced(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		now := time.Now().UTC()
		_, err := d.ExecContext(context.Background(), d.Rebind(
			`INSERT INTO nodes (uid, user_id, name, kind, created_at, modified_at) VALUES (?, 999, 'x', 'dir', ?, ?)`),
			nextUID(), now, now)
		wantViolation(t, err, "foreign key", "node for missing user")
	})
}

// Since migration 00002 a dedupe key is unique among pending jobs only: a
// running job of the key may coexist with one pending follow-up.
func TestJobDedupeKeyUniqueOnlyWhilePending(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		insert := func(state string) error {
			_, err := d.ExecContext(ctx, d.Rebind(
				`INSERT INTO jobs (kind, payload_json, state, run_at, dedupe_key, created_at) VALUES ('k', '{}', ?, ?, 'key-1', ?)`),
				state, time.Now().UTC(), time.Now().UTC())
			return err
		}
		if err := insert("done"); err != nil {
			t.Fatalf("done job: %v", err)
		}
		if err := insert("pending"); err != nil {
			t.Fatalf("pending job beside done one: %v", err)
		}
		if err := insert("running"); err != nil {
			t.Fatalf("running job beside pending one: %v", err)
		}
		wantViolation(t, insert("pending"), "unique", "second pending job with same dedupe_key")
		if err := insert("failed"); err != nil {
			t.Fatalf("failed job beside pending one: %v", err)
		}
	})
}

func TestTimestampRoundTripUTC(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		u := insertUser(t, d, "alice")
		// Microsecond precision is the common denominator (PostgreSQL TIMESTAMP).
		instant := time.Date(2026, 12, 2, 23, 59, 58, 123456000, time.UTC)
		inputs := map[string]time.Time{
			"utc":     instant,
			"non-utc": instant.In(time.FixedZone("UTC+3", 3*3600)),
		}
		for name, in := range inputs {
			if _, err := d.ExecContext(ctx, d.Rebind(`UPDATE users SET disabled_at = ? WHERE id = ?`), in, u); err != nil {
				t.Fatalf("%s: update: %v", name, err)
			}
			var got time.Time
			if err := d.QueryRowContext(ctx, d.Rebind(`SELECT disabled_at FROM users WHERE id = ?`), u).Scan(&got); err != nil {
				t.Fatalf("%s: scan: %v", name, err)
			}
			if !got.Equal(instant) {
				t.Fatalf("%s: round trip got %v, want %v", name, got, instant)
			}
			if got.Location() != time.UTC {
				t.Fatalf("%s: read back in %v, want UTC", name, got.Location())
			}

			// SQL comparisons must follow time order, which on SQLite means the
			// stored text must be normalised to UTC.
			var n int
			if err := d.QueryRowContext(ctx, d.Rebind(`SELECT COUNT(*) FROM users WHERE disabled_at < ?`),
				instant.Add(time.Millisecond)).Scan(&n); err != nil {
				t.Fatalf("%s: compare: %v", name, err)
			}
			if n != 1 {
				t.Fatalf("%s: disabled_at < instant+1ms matched %d rows, want 1", name, n)
			}
		}
	})
}

func TestInTxCommitsAndRollsBack(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		set := func(key string) func(*sql.Tx) error {
			return func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, d.Rebind(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '1', ?)`),
					key, time.Now().UTC())
				return err
			}
		}
		if err := d.InTx(ctx, set("committed")); err != nil {
			t.Fatalf("commit tx: %v", err)
		}
		boom := errors.New("boom")
		err := d.InTx(ctx, func(tx *sql.Tx) error {
			if err := set("rolled-back")(tx); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("InTx error = %v, want boom", err)
		}
		var keys []string
		rows, err := d.QueryContext(ctx, `SELECT key FROM settings ORDER BY key`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(keys) != 1 || keys[0] != "committed" {
			t.Fatalf("settings keys = %v, want [committed]", keys)
		}
	})
}

// TestInTxConcurrentReadThenWrite guards against SQLite's deferred-transaction
// deadlock: two connections that both read and then write would make one of
// them fail with SQLITE_BUSY immediately (busy_timeout does not apply).
// BEGIN IMMEDIATE serialises them instead.
func TestInTxConcurrentReadThenWrite(t *testing.T) {
	dbtest.ForEachDSN(t, func(t *testing.T, driver, dsn string) {
		ctx := context.Background()
		const workers = 2
		handles := make([]*db.DB, workers)
		for i := range handles {
			d, err := db.Open(ctx, driver, dsn)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			t.Cleanup(func() { d.Close() })
			handles[i] = d
		}

		var wg sync.WaitGroup
		errs := make([]error, workers)
		start := make(chan struct{})
		for i, d := range handles {
			wg.Go(func() {
				<-start
				errs[i] = d.InTx(ctx, func(tx *sql.Tx) error {
					var n int
					if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings`).Scan(&n); err != nil {
						return err
					}
					time.Sleep(100 * time.Millisecond)
					_, err := tx.ExecContext(ctx, d.Rebind(`INSERT INTO settings (key, value_json, updated_at) VALUES (?, '1', ?)`),
						string(rune('a'+i)), time.Now().UTC())
					return err
				})
			})
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("worker %d: %v", i, err)
			}
		}
	})
}

// fixture inserts a user, a directory, a file node with one sent part in a
// channel, and an upload session (parent: the directory) with one part.
type fixture struct {
	user, dir, file, channel, upload int64
}

func newFixture(t *testing.T, d *db.DB) fixture {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	var f fixture
	f.user = insertUser(t, d, "alice")
	var err error
	if f.dir, err = insertDir(d, f.user, nil, "dir"); err != nil {
		t.Fatalf("dir: %v", err)
	}
	row := func(what, q string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := d.QueryRowContext(ctx, d.Rebind(q), args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return id
	}
	exec := func(what, q string, args ...any) {
		t.Helper()
		if _, err := d.ExecContext(ctx, d.Rebind(q), args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	f.channel = row("channel", `INSERT INTO channels (telegram_id, vault_message_id, created_at) VALUES (1000123, 7, ?) RETURNING id`, now)
	f.file = row("file", `INSERT INTO nodes (uid, user_id, parent_id, name, kind, size, content_hash, encrypted, enc_header, created_at, modified_at)
		VALUES (?, ?, ?, 'f', 'file', 10, 'ch1', TRUE, ?, ?, ?) RETURNING id`, nextUID(), f.user, f.dir, []byte{1, 2, 3}, now, now)
	exec("file part", `INSERT INTO file_parts (node_id, part_no, channel_id, message_id, plain_offset, plain_size, stored_size, part_hash)
		VALUES (?, 1, ?, 42, 0, 10, 10, 'ph')`, f.file, f.channel)
	f.upload = row("upload", `INSERT INTO upload_sessions (uid, user_id, parent_id, name, size, encrypted, enc_header, mtime, state, created_at, updated_at, expires_at)
		VALUES (?, ?, ?, 'u', 20, TRUE, ?, ?, 'uploading', ?, ?, ?) RETURNING id`, nextUID(), f.user, f.dir, []byte{4, 5}, now, now, now, now)
	exec("upload part", `INSERT INTO upload_parts (upload_id, part_no, channel_id, tg_file_id, pieces_total, plain_offset, plain_size, stored_size, segment_digests, message_id)
		VALUES (?, 1, ?, 99, 1, 0, 20, 20, ?, 43)`, f.upload, f.channel, make([]byte, 64))
	return f
}

// TestResumeStateColumnsRoundTrip: the state a restarted upload needs (file
// header, mtime, segment digests) and the vault message id survive storage
// byte for byte in both dialects.
func TestResumeStateColumnsRoundTrip(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		f := newFixture(t, d)
		digests := make([]byte, 64)
		for i := range digests {
			digests[i] = byte(255 - i)
		}
		mtime := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
		if _, err := d.ExecContext(ctx, d.Rebind(`UPDATE upload_sessions SET mtime = ? WHERE id = ?`), mtime, f.upload); err != nil {
			t.Fatal(err)
		}
		if _, err := d.ExecContext(ctx, d.Rebind(`UPDATE upload_parts SET segment_digests = ? WHERE upload_id = ?`), digests, f.upload); err != nil {
			t.Fatal(err)
		}
		var (
			nodeHeader, upHeader, gotDigests []byte
			gotMtime                         time.Time
			vault                            int64
		)
		if err := d.QueryRowContext(ctx, d.Rebind(`SELECT enc_header FROM nodes WHERE id = ?`), f.file).Scan(&nodeHeader); err != nil {
			t.Fatal(err)
		}
		if err := d.QueryRowContext(ctx, d.Rebind(`SELECT enc_header, mtime FROM upload_sessions WHERE id = ?`), f.upload).Scan(&upHeader, &gotMtime); err != nil {
			t.Fatal(err)
		}
		if err := d.QueryRowContext(ctx, d.Rebind(`SELECT segment_digests FROM upload_parts WHERE upload_id = ?`), f.upload).Scan(&gotDigests); err != nil {
			t.Fatal(err)
		}
		if err := d.QueryRowContext(ctx, d.Rebind(`SELECT vault_message_id FROM channels WHERE id = ?`), f.channel).Scan(&vault); err != nil {
			t.Fatal(err)
		}
		if string(nodeHeader) != "\x01\x02\x03" || string(upHeader) != "\x04\x05" || string(gotDigests) != string(digests) ||
			!gotMtime.Equal(mtime) || vault != 7 {
			t.Fatalf("round trip: node header %x, upload header %x, digests ok=%v, mtime %v, vault %d",
				nodeHeader, upHeader, string(gotDigests) == string(digests), gotMtime, vault)
		}
	})
}

// TestDeletesNeverEraseSentMessageRecords: file_parts and upload_parts are
// the only record of messages already sent to Telegram; a delete of their
// owner must fail rather than cascade, or the messages would be orphaned
// forever.
func TestDeletesNeverEraseSentMessageRecords(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		f := newFixture(t, d)
		del := func(table string, id int64) error {
			_, err := d.ExecContext(ctx, d.Rebind(`DELETE FROM `+table+` WHERE id = ?`), id)
			return err
		}
		count := func(q string, args ...any) int {
			t.Helper()
			var n int
			if err := d.QueryRowContext(ctx, d.Rebind(q), args...).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}

		wantViolation(t, del("nodes", f.file), "foreign key", "delete file node with parts")
		wantViolation(t, del("upload_sessions", f.upload), "foreign key", "delete upload session with parts")
		wantViolation(t, del("users", f.user), "foreign key", "delete user owning nodes")
		if n := count(`SELECT COUNT(*) FROM file_parts WHERE node_id = ?`, f.file); n != 1 {
			t.Fatalf("file parts after refused deletes: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM upload_parts WHERE upload_id = ?`, f.upload); n != 1 {
			t.Fatalf("upload parts after refused deletes: %d", n)
		}

		// Removing the upload's target folder keeps the session (and its
		// sent parts) and only clears the parent.
		if _, err := d.ExecContext(ctx, d.Rebind(`DELETE FROM file_parts WHERE node_id = ?`), f.file); err != nil {
			t.Fatal(err)
		}
		if err := del("nodes", f.file); err != nil {
			t.Fatalf("delete file node after its parts: %v", err)
		}
		if err := del("nodes", f.dir); err != nil {
			t.Fatalf("delete folder targeted by an upload: %v", err)
		}
		var parent sql.NullInt64
		if err := d.QueryRowContext(ctx, d.Rebind(`SELECT parent_id FROM upload_sessions WHERE id = ?`), f.upload).Scan(&parent); err != nil {
			t.Fatalf("upload session gone with its folder: %v", err)
		}
		if parent.Valid {
			t.Fatalf("upload session parent_id = %d, want NULL", parent.Int64)
		}
	})
}

// TestNodesContentHashIndexed: dedup looks nodes up by content hash on
// every upload; both dialects must index it.
func TestNodesContentHashIndexed(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		q := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'nodes_content_hash'`
		if d.Dialect == db.Postgres {
			q = `SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'nodes_content_hash'`
		}
		var n int
		if err := d.QueryRowContext(context.Background(), q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatal("index nodes_content_hash missing")
		}
	})
}

func TestMigrateAppliesIndependentlyNumberedLowerMigration(t *testing.T) {
	dbtest.ForEachDSN(t, func(t *testing.T, driver, dsn string) {
		ctx := t.Context()
		d, err := db.Open(ctx, driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		// Simulate a database which received the higher-numbered phase 1
		// migrations before a lower-numbered protocol migration was merged.
		for _, stmt := range []string{
			"ALTER TABLE upload_sessions DROP COLUMN replace_node_id",
			"DROP TABLE application_passwords",
			"DELETE FROM goose_db_version WHERE version_id=14",
		} {
			if _, err := d.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		upgraded, err := db.Open(ctx, driver, dsn)
		if err != nil {
			t.Fatalf("upgrade with earlier missing migration: %v", err)
		}
		defer upgraded.Close()
		var versions int
		if err := upgraded.QueryRowContext(ctx, "SELECT COUNT(*) FROM goose_db_version WHERE version_id IN (14,20,21,22) AND is_applied=TRUE").Scan(&versions); err != nil || versions != 4 {
			t.Fatalf("expected earlier and later migrations to remain applied: %d, %v", versions, err)
		}
	})
}

// Seed databases with the real migrations shipped by each branch, then
// open them through the combined build. In the Phase 1 lineage migration
// 15 must run after 20–22 have already been applied.
func TestMigrateCombinedLineages(t *testing.T) {
	for _, lineage := range []string{"phase1", "s3"} {
		t.Run(lineage, func(t *testing.T) {
			dbtest.ForEachDSN(t, func(t *testing.T, driver, dsn string) {
				ctx := t.Context()
				migrations := os.DirFS(filepath.Join("migrations", driver))
				files, err := fs.ReadDir(migrations, ".")
				if err != nil {
					t.Fatal(err)
				}
				prior := make(fstest.MapFS)
				for _, file := range files {
					version, err := goose.NumericComponent(file.Name())
					if err != nil {
						t.Fatal(err)
					}
					if (lineage == "phase1" && (version == 15 || version > 22)) || (lineage == "s3" && version > 15) {
						continue
					}
					data, err := fs.ReadFile(migrations, file.Name())
					if err != nil {
						t.Fatal(err)
					}
					prior[file.Name()] = &fstest.MapFile{Data: data}
				}
				sqlDriver, dialect := "sqlite", goose.DialectSQLite3
				if driver == "postgres" {
					sqlDriver, dialect = "pgx", goose.DialectPostgres
				}
				original, err := sql.Open(sqlDriver, dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = original.Close() })
				provider, err := goose.NewProvider(dialect, original, prior)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := provider.Up(ctx); err != nil {
					t.Fatal(err)
				}
				for _, query := range []string{
					`INSERT INTO users (username,password_hash,created_at) VALUES ('existing','fixture',CURRENT_TIMESTAMP)`,
					`INSERT INTO accounts (kind,created_at) VALUES ('bot',CURRENT_TIMESTAMP)`,
					`INSERT INTO nodes (uid,user_id,name,kind,size,created_at,modified_at)
						VALUES ('00000000000000000000000000000001',1,'existing','file',1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
				} {
					if _, err := original.ExecContext(ctx, query); err != nil {
						t.Fatal(err)
					}
				}
				var update string
				var wantETag sql.NullString
				wantLimit := 2
				if lineage == "phase1" {
					update = "UPDATE accounts SET max_concurrent_parts=4 WHERE id=1"
					wantLimit = 4
				} else {
					update = "UPDATE nodes SET s3_etag='existing-etag' WHERE id=1"
					wantETag = sql.NullString{String: "existing-etag", Valid: true}
				}
				if _, err := original.ExecContext(ctx, update); err != nil {
					t.Fatal(err)
				}
				if err := original.Close(); err != nil {
					t.Fatal(err)
				}
				upgraded, err := db.Open(ctx, driver, dsn)
				if err != nil {
					t.Fatalf("upgrade %s lineage: %v", lineage, err)
				}
				defer upgraded.Close()
				var etag sql.NullString
				var limit int
				var versions int
				if err := upgraded.QueryRowContext(ctx, `SELECT n.s3_etag, a.max_concurrent_parts,
					(SELECT COUNT(*) FROM goose_db_version WHERE version_id IN (14,15,20,21,22) AND is_applied=TRUE)
					FROM nodes n CROSS JOIN accounts a WHERE n.name='existing' AND a.id=1`).
					Scan(&etag, &limit, &versions); err != nil || etag != wantETag || limit != wantLimit || versions != 5 {
					t.Fatalf("upgraded data or migrations missing: etag=%+v limit=%d versions=%d, %v", etag, limit, versions, err)
				}
			})
		})
	}
}

func TestNodeNameFoldMigration(t *testing.T) {
	dbtest.ForEachDSN(t, func(t *testing.T, driver, dsn string) {
		ctx := t.Context()
		d, err := db.Open(ctx, driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		dialect := goose.DialectSQLite3
		if driver == "postgres" {
			dialect = goose.DialectPostgres
		}
		provider, err := goose.NewProvider(dialect, d.DB, os.DirFS(filepath.Join("migrations", driver)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, 27); err != nil {
			t.Fatal(err)
		}
		if _, err := insertDir(d, insertUser(t, d, "owner"), nil, "İŞ-IĞDIR-ı"); err != nil {
			t.Fatal(err)
		}
		upgraded, err := db.Open(ctx, driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer upgraded.Close()
		var fold string
		if err := upgraded.QueryRowContext(ctx, "SELECT name_fold FROM nodes").Scan(&fold); err != nil || fold != "iş-iğdir-i" {
			t.Fatalf("upgraded name_fold = %q, error %v", fold, err)
		}
	})
}

// Upgrading to Kratos drops credentials and sessions and nothing else.
func TestKratosMigrationKeepsAccountsAndFiles(t *testing.T) {
	dbtest.ForEachDSN(t, func(t *testing.T, driver, dsn string) {
		ctx := t.Context()
		d, err := db.Open(ctx, driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		dialect := goose.DialectSQLite3
		if driver == "postgres" {
			dialect = goose.DialectPostgres
		}
		provider, err := goose.NewProvider(dialect, d.DB, os.DirFS(filepath.Join("migrations", driver)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, 34); err != nil {
			t.Fatal(err)
		}
		for _, query := range []string{
			`INSERT INTO users (username,password_hash,totp_secret_enc,totp_last_step,role,created_at) VALUES ('owner','hash',NULL,7,'admin',CURRENT_TIMESTAMP)`,
			`INSERT INTO users (username,password_hash,role,created_at) VALUES ('friend','','user',CURRENT_TIMESTAMP)`,
			`INSERT INTO sessions (token_hash,user_id,created_at,expires_at,last_seen) VALUES ('t',1,'2026-01-01 00:00:00','2026-03-01 00:00:00','2026-02-03 04:05:06')`,
			`INSERT INTO user_oidc_identities (user_id,issuer,subject,email,created_at) VALUES (2,'https://auth.example.com','legacy-2','friend@example.com',CURRENT_TIMESTAMP)`,
			`INSERT INTO nodes (uid,user_id,name,name_fold,kind,size,created_at,modified_at)
				VALUES ('00000000000000000000000000000001',2,'kept','kept','file',1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
			`INSERT INTO application_passwords (id,user_id,label,secret_hash,created_at) VALUES ('app',2,'rclone','h',CURRENT_TIMESTAMP)`,
		} {
			if _, err := d.ExecContext(ctx, query); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		var seen time.Time
		var role string
		if err := d.QueryRowContext(ctx, "SELECT role,last_seen_at FROM users WHERE username='owner' AND kratos_id IS NULL").Scan(&role, &seen); err != nil ||
			role != "admin" || !seen.Equal(time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)) {
			t.Fatalf("owner after upgrade: role=%q seen=%v err=%v", role, seen, err)
		}
		var kept int
		if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u JOIN user_oidc_identities i ON i.user_id=u.id AND i.subject='legacy-2'
			JOIN nodes n ON n.user_id=u.id JOIN application_passwords p ON p.user_id=u.id WHERE u.username='friend'`).Scan(&kept); err != nil || kept != 1 {
			t.Fatalf("friend's data after upgrade: %d, %v", kept, err)
		}
		// One identity can only ever own one account.
		if _, err := d.ExecContext(ctx, "UPDATE users SET kratos_id='same'"); err == nil {
			t.Fatal("two users share an identity")
		}
	})
}
