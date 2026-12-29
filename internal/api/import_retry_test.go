package api

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// startImport queues an import of one file from the user account.
func (f *importFixture) startImport(t *testing.T, message int64, content string) int64 {
	t.Helper()
	name := fmt.Sprintf("file %d.bin", message)
	f.storage.AddChatFile(tg.AccountID(f.user), tg.ImportFile{ChatID: -1000000000001, AccessHash: 11,
		MessageID: message, Filename: name, MIME: "application/octet-stream"}, []byte(content))
	return importStart(t, f.handler(), f.login(t, 1), "/api/imports/account",
		fmt.Sprintf(`{"account_id":%q,"chat_id":"-1000000000001","access_hash":"11","target_parent_id":"0","files":[%s]}`,
			strconv.FormatInt(f.user, 10), importFileJSON(strconv.FormatInt(message, 10), name, "application/octet-stream", int64(len(content))))).ID
}

func (f *importFixture) item(t *testing.T, session int64) (state, note string, node *int64) {
	t.Helper()
	if err := f.s.db.QueryRowContext(t.Context(), f.s.db.Rebind("SELECT state,error,node_id FROM import_items WHERE session_id = ?"), session).
		Scan(&state, &note, &node); err != nil {
		t.Fatal(err)
	}
	return state, note, node
}

// importCalls are the two calls an import makes with its source account.
// Without a server-side copy it falls back to a download.
var importCalls = map[string]func(*importFixture, error){
	"CopyImportFile": func(f *importFixture, err error) { f.storage.FailNext("CopyImportFile", err) },
	"ReadImportFile": func(f *importFixture, err error) {
		f.storage.FailNext("CopyImportFile", tg.ErrUnsupported)
		f.storage.FailNext("ReadImportFile", err)
	},
}

func TestImportReportsItsAccount(t *testing.T) {
	for call, fail := range importCalls {
		t.Run(call, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				f := importFixtureFor(t, database)
				session := f.startImport(t, 1, "content")
				fail(f, tg.FloodWait{Seconds: 600})
				var after jobs.RetryAfter
				if err := f.runJob(t, session); !errors.As(err, &after) || !endsIn(after.At, 600*time.Second) {
					t.Fatalf("flooded import = %v, want a retry after the pause", err)
				}
				if !endsIn(pausedUntil(t, f.s, f.user), 600*time.Second) || !pausedUntil(t, f.s, f.bot).IsZero() {
					t.Fatal("want exactly the source account paused")
				}
				if state, note, _ := f.item(t, session); state != "queued" {
					t.Fatalf("item %s: %s", state, note)
				}
				f.exec(t, "UPDATE accounts SET paused_until = NULL")
				if err := f.runJob(t, session); err != nil {
					t.Fatal(err)
				}
				if state, note, _ := f.item(t, session); state != "completed" {
					t.Fatalf("item %s: %s", state, note)
				}

				session = f.startImport(t, 2, "content")
				fail(f, tg.ErrAuthRevoked)
				if err := f.runJob(t, session); err != nil {
					t.Fatal(err)
				}
				var enabled bool
				f.row(t, &enabled, "SELECT enabled FROM accounts WHERE id = ?", f.user)
				if state, _, _ := f.item(t, session); state != "failed" || enabled {
					t.Fatalf("revoked account: item %s, account enabled = %v", state, enabled)
				}
			})
		})
	}
}

func TestImportRetriesTransientFailures(t *testing.T) {
	network := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
	for call, fail := range importCalls {
		t.Run(call, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				f := importFixtureFor(t, database)
				retry := func(session int64, failure error, wait time.Duration) {
					t.Helper()
					fail(f, failure)
					var after jobs.RetryAfter
					if err := f.runJob(t, session); !errors.As(err, &after) || time.Until(after.At) > wait || time.Until(after.At) < wait-10*time.Second {
						t.Fatalf("run = %v, want a retry in %v", err, wait)
					}
					if state, note, _ := f.item(t, session); state != "queued" || note != "Telegram is temporarily unreachable" {
						t.Fatalf("item %s: %s", state, note)
					}
				}
				recovers := f.startImport(t, 1, "content")
				retry(recovers, network, 15*time.Second)
				retry(recovers, tgerr.New(500, "INTERNAL"), 30*time.Second)
				if err := f.runJob(t, recovers); err != nil {
					t.Fatal(err)
				}
				state, note, node := f.item(t, recovers)
				if state != "completed" || node == nil {
					t.Fatalf("item %s: %s", state, note)
				}
				if data, err := readNode(t, f.s, *node); err != nil || string(data) != "content" {
					t.Fatalf("imported %q, %v", data, err)
				}

				lost := f.startImport(t, 2, "content")
				for n := range importRetryLimit {
					retry(lost, network, importRetryBackoff<<n)
				}
				fail(f, network)
				if err := f.runJob(t, lost); err != nil {
					t.Fatal(err)
				}
				if state, _, _ := f.item(t, lost); state != "failed" {
					t.Fatalf("item %s after %d retries", state, importRetryLimit)
				}
				if len(f.s.importRetries) != 0 {
					t.Fatalf("retry counts left over: %v", f.s.importRetries)
				}
				if n := sessionsIn(t, f.s, "uploading"); n != 0 {
					t.Fatalf("%d uploads of failed runs left", n)
				}
			})
		})
	}
}

func TestServerSideImportSkipsCaptionSync(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := importFixtureFor(t, database)
		session := f.startImport(t, 1, "content")
		if err := f.runJob(t, session); err != nil {
			t.Fatal(err)
		}
		state, note, node := f.item(t, session)
		if state != "completed" || node == nil || f.storage.Stats().Calls["ReadImportFile"] != 0 {
			t.Fatalf("item %s: %s", state, note)
		}
		finalCaption(t, f.s, f.storage, *node, "/file 1.bin")
	})
}
