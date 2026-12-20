package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	arc "github.com/GokhanOfficial/telegramdrive/internal/archive"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func TestArchiveJobs(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := previewAPI(t, database)
		upload := func(name string, b []byte) string {
			return strings.Split(uploadPreviewFile(t, database, h, c, name, "", b), "/")[3]
		}
		id := upload("source.txt", []byte("original content"))
		start := func(op, body string) archiveJob {
			w := phase1Request(t, h, c, "POST", "/api/archive/"+op, body, 202, "")
			var result struct{ Job archiveJob }
			if e := json.Unmarshal(w.Body.Bytes(), &result); e != nil || result.Job.ID == "" {
				t.Fatal(w.Body)
			}
			return result.Job
		}
		wait := func(id, state string) archiveJob {
			for range 500 {
				w := phase1Request(t, h, c, "GET", "/api/archive/jobs/"+id, "", 200, "")
				var j archiveJob
				if e := json.Unmarshal(w.Body.Bytes(), &j); e != nil {
					t.Fatal(e)
				}
				if j.Finished != nil {
					if j.State != state {
						t.Fatalf("expected %s: %s", state, w.Body)
					}
					return j
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("timed out")
			return archiveJob{}
		}
		body := fmt.Sprintf(`{"ids":[%q],"name":"packed","parent_id":"0"}`, id)
		r := httptest.NewRequest("POST", "/api/archive/compress", strings.NewReader(body))
		r.AddCookie(c)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal(w.Code)
		}
		z := wait(start("compress", body).ID, "succeeded")
		if *z.Name != "packed.zip" || z.Done != 1 {
			t.Fatal(z)
		}
		extract := fmt.Sprintf(`{"node_id":%q}`, *z.Target)
		listing := phase1Request(t, h, c, "POST", "/api/archive/inspect", extract, 200, "")
		if !strings.Contains(listing.Body.String(), `"entry_count":1`) {
			t.Fatal(listing.Body)
		}
		for _, name := range []string{"packed", "packed (1)"} {
			j := wait(start("extract", extract).ID, "succeeded")
			if *j.Name != name || j.Done != 1 {
				t.Error(j)
			}
			var child string
			var mtime time.Time
			if e := database.QueryRowContext(t.Context(), database.Rebind("SELECT id,modified_at FROM nodes WHERE parent_id=? AND name='source.txt'"), *j.Target).Scan(&child, &mtime); e != nil {
				t.Fatal(e)
			}
			got := phase1Request(t, h, c, "GET", "/api/nodes/"+child+"/content", "", 200, "")
			if got.Body.String() != "original content" || mtime.Unix() != 1764670000 {
				t.Fatal(got.Body, mtime)
			}
		}
		phase1Request(t, h, c, "POST", "/api/admin/users", `{"username":"other","password":"other-test-password","role":"user"}`, 201, "")
		other := phase1Request(t, h, nil, "POST", "/api/auth/login", `{"username":"other","password":"other-test-password"}`, 200, "").Result().Cookies()[0]
		phase1Request(t, h, other, "GET", "/api/archive/jobs/"+z.ID, "", 404, "not_found")
		phase1Request(t, h, other, "POST", "/api/archive/jobs/"+z.ID+"/cancel", "", 404, "not_found")
		phase1Request(t, h, other, "POST", "/api/archive/extract", extract, 404, "not_found")
		if w := phase1Request(t, h, other, "GET", "/api/archive/jobs", "", 200, ""); strings.Contains(w.Body.String(), z.ID) {
			t.Fatal(w.Body)
		}
		var dup bytes.Buffer
		dz := zip.NewWriter(&dup)
		for _, name := range []string{"logs/", "logs/", "logs/a.txt", "logs/a.txt"} {
			if _, e := dz.Create(name); e != nil {
				t.Fatal(e)
			}
		}
		dz.Close()
		dj := wait(start("extract", fmt.Sprintf(`{"node_id":%q}`, upload("dup.zip", dup.Bytes()))).ID, "succeeded")
		var dirs, files int
		if e := database.QueryRowContext(t.Context(), database.Rebind("SELECT count(*) FROM nodes WHERE parent_id=?"), *dj.Target).Scan(&dirs); e != nil || dirs != 1 {
			t.Error("directory count", dirs, e)
		}
		if e := database.QueryRowContext(t.Context(), database.Rebind("SELECT count(*) FROM nodes f JOIN nodes d ON f.parent_id=d.id WHERE d.parent_id=? AND d.name='logs' AND f.name IN ('a.txt','a (1).txt')"), *dj.Target).Scan(&files); e != nil || files != 2 {
			t.Error("duplicate files", files, e)
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		part, _ := zw.CreateHeader(&zip.FileHeader{Name: "broken", Method: zip.Store})
		part.Write([]byte("dataloss"))
		zw.Close()
		b := buf.Bytes()
		b[bytes.Index(b, []byte("dataloss"))] ^= 1
		broken := upload("broken.zip", b)
		failed := wait(start("extract", fmt.Sprintf(`{"node_id":%q}`, broken)).ID, "failed")
		var trashed bool
		if failed.Target == nil || database.QueryRowContext(t.Context(), database.Rebind("SELECT trashed_at IS NOT NULL FROM nodes WHERE id=?"), *failed.Target).Scan(&trashed) != nil || !trashed {
			t.Fatal("partial output was not trashed")
		}
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(prev)
		fixture, e := os.ReadFile("../archive/testdata/aes.zip")
		if e != nil {
			t.Fatal(e)
		}
		encrypted := upload("encrypted.zip", fixture)
		bad := wait(start("extract", fmt.Sprintf(`{"node_id":%q,"password":"archive-test-marker"}`, encrypted)).ID, "failed")
		if bad.Error == nil || bad.Error.Code != "wrong_password" {
			t.Fatal("incorrect password classification")
		}
		history := phase1Request(t, h, c, "GET", "/api/archive/jobs", "", 200, "")
		if strings.Contains(history.Body.String(), "archive-test-marker") {
			t.Fatal("password in history")
		}
		good := wait(start("extract", fmt.Sprintf(`{"node_id":%q,"password":"fixture"}`, encrypted)).ID, "succeeded")
		if good.Done != 1 || good.Bytes != 16 {
			t.Fatal("encrypted extraction failed")
		}
		// Hold only this server's worker slot while testing queued jobs.
		queuedServer := &server{db: database, config: &config.Config{DataDir: t.TempDir()}}
		mux := http.NewServeMux()
		stop := queuedServer.startArchives(mux)
		defer stop()
		h = mux
		queuedServer.archiveSlot <- struct{}{}
		queued := start("extract", fmt.Sprintf(`{"node_id":%q,"password":"archive-test-marker"}`, *z.Target))
		url := "/api/archive/jobs/" + queued.ID
		phase1Request(t, h, c, "DELETE", url, "", 409, "job_active")
		phase1Request(t, h, c, "POST", url+"/cancel", "", 200, "")
		wait(queued.ID, "canceled")
		var raw string
		if e := database.QueryRowContext(t.Context(), database.Rebind("SELECT result FROM archive_jobs WHERE id=?"), queued.ID).Scan(&raw); e != nil || strings.Contains(raw+logs.String(), "archive-test-marker") {
			t.Fatal("password persistence check failed")
		}
		phase1Request(t, h, c, "DELETE", url, "", 204, "")
		phase1Request(t, h, c, "GET", url, "", 404, "not_found")
		for range 5 {
			start("extract", extract)
		}
		phase1Request(t, h, c, "POST", "/api/archive/compress", body, 429, "archive_queue_full")
	})
}

func TestArchiveDiskBudget(t *testing.T) {
	s := &server{}
	s.archives.limits = config.ArchiveConfig{SpoolDir: t.TempDir(), MaxDiskBytes: 4}
	d := protocolDrive{s: s}
	if _, e := d.stageArchive(t.Context(), strings.NewReader("12345")); e != arc.Disk {
		t.Fatal(e)
	}
	f, e := d.stageArchive(t.Context(), strings.NewReader("1234"))
	if e != nil {
		t.Fatal(e)
	}
	f.release()
}

func TestArchiveInterrupted(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := previewAPI(t, database)
		s := &server{db: database}
		d := protocolDrive{s: s, owner: 1}
		n, e := d.folder(t.Context(), 0, "partial")
		if e != nil {
			t.Fatal(e)
		}
		j := archiveJob{ID: "recovery", State: "running", Kind: "extract", Created: time.Now().UTC(), Target: &n.ID}
		if e = d.saveArchive(&j); e != nil {
			t.Fatal(e)
		}
		s.interruptArchives()
		fresh := phase1Request(t, h, c, "GET", "/api/archive/jobs/recovery", "", 200, "")
		if !strings.Contains(fresh.Body.String(), `"state":"running"`) {
			t.Fatal(fresh.Body)
		}
		j.Updated = time.Now().Add(-4 * time.Minute)
		raw, _ := json.Marshal(j)
		if _, e = database.ExecContext(t.Context(), database.Rebind("UPDATE archive_jobs SET result=? WHERE id=?"), string(raw), j.ID); e != nil {
			t.Fatal(e)
		}
		s.interruptArchives()
		w := phase1Request(t, h, c, "GET", "/api/archive/jobs/recovery", "", 200, "interrupted")
		if !strings.Contains(w.Body.String(), `"state":"failed"`) {
			t.Fatal(w.Body)
		}
		var trashed bool
		if e = database.QueryRowContext(t.Context(), database.Rebind("SELECT trashed_at IS NOT NULL FROM nodes WHERE id=?"), n.ID).Scan(&trashed); e != nil || !trashed {
			t.Fatal(e, trashed)
		}
	})
}

func TestArchiveValidationError(t *testing.T) {
	for _, e := range []error{caption.ErrNameInvalid, caption.ErrPathInvalid, caption.ErrPathTooLong} {
		if archiveError(e) != arc.Invalid {
			t.Error(e)
		}
	}
}
func TestArchiveAbsoluteLimit(t *testing.T) {
	old := debug.SetMemoryLimit(1)
	defer debug.SetMemoryLimit(old)
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	watchArchiveMemory(ctx, stop, 1<<30)
	select {
	case <-ctx.Done():
		if context.Cause(ctx) != arc.Memory {
			t.Fatal(context.Cause(ctx))
		}
	case <-time.After(time.Second):
		t.Fatal("warm heap ignored")
	}
}

func TestArchiveMemoryHeadroom(t *testing.T) {
	oldLimit, oldHeap := archiveMemoryLimit, archiveHeap
	defer func() { archiveMemoryLimit, archiveHeap = oldLimit, oldHeap }()
	heap := uint64(600 << 20)
	archiveHeap = func() uint64 { return heap }
	archiveMemoryLimit = func() int64 { return 1300 << 20 }
	// 1300 - 600 - 128 MiB of headroom is below the configured 1 GiB budget.
	if got := memoryBudget(1 << 30); got != 572<<20 {
		t.Fatal(got)
	}
	heap = 1250 << 20
	if got := memoryBudget(1 << 30); got != 0 {
		t.Fatal(got)
	}
	archiveMemoryLimit = func() int64 { return math.MaxInt64 }
	if got := memoryBudget(1 << 30); got != 1<<30 {
		t.Fatal(got)
	}
	// A warm heap makes the compress admission refuse before any work starts.
	archiveMemoryLimit = func() int64 { return 1300 << 20 }
	s := &server{}
	s.archives.limits = config.ArchiveConfig{MaxMemoryBytes: 1 << 30}
	if e := (protocolDrive{s: s}).compress(t.Context(), archiveRequest{}, &archiveJob{}); e != arc.Memory {
		t.Fatal(e)
	}
}

func TestArchiveHeartbeat(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		previewAPI(t, database)
		s := &server{db: database}
		d := protocolDrive{s: s, owner: 1}
		j := archiveJob{ID: "beat", State: "running", Kind: "extract", Created: time.Now().UTC()}
		if e := d.saveArchive(&j); e != nil {
			t.Fatal(e)
		}
		old := j
		old.Updated = time.Now().Add(-4 * time.Minute)
		raw, _ := json.Marshal(old)
		if _, e := database.ExecContext(t.Context(), database.Rebind("UPDATE archive_jobs SET result=? WHERE id=?"), string(raw), j.ID); e != nil {
			t.Fatal(e)
		}
		d.touchArchive(t.Context(), j.ID)
		s.interruptArchives()
		var state string
		if e := database.QueryRowContext(t.Context(), database.Rebind("SELECT state FROM archive_jobs WHERE id=?"), j.ID).Scan(&state); e != nil || state != "running" {
			t.Fatal("heartbeat did not protect the job", state, e)
		}
	})
}

func TestVolumeReaderTruncation(t *testing.T) {
	vr := volumeReader{ctx: t.Context(), id: 1, current: &archiveReaderAt{reader: &downloadReader{ctx: t.Context(), size: 2, cache: []byte("PK"), parts: []downloadPart{{size: 2, stored: 2, readers: []tg.AccountID{1}}}}}}
	r := vr.reader(1)
	for _, offset := range []int64{0, 2} {
		if _, err := r.ReadAt(make([]byte, 6), offset); err != io.ErrUnexpectedEOF && err != io.EOF {
			t.Fatalf("expected short read, got %v", err)
		}
	}
	_, err := arc.Walk(t.Context(), arc.Volumes{{Name: "truncated.zip", Size: 16, ReaderAt: r}}, config.ArchiveConfig{MaxMemoryBytes: 32 << 20}, "", nil, nil)
	if err != arc.Invalid || vr.err != nil {
		t.Fatalf("walk=%v storage=%v", err, vr.err)
	}

	// A truncated Telegram window mid-file (io.ErrUnexpectedEOF before reader.size) must surface as storage unavailable.
	short := volumeReader{ctx: t.Context(), id: 1, current: &archiveReaderAt{reader: &downloadReader{
		ctx:     t.Context(),
		size:    100,
		storage: shortReadStorage{},
		parts:   []downloadPart{{size: 100, stored: 100, readers: []tg.AccountID{1}}},
	}}}
	if _, err := short.reader(1).ReadAt(make([]byte, 16), 0); err != io.ErrUnexpectedEOF || short.err != unavailable {
		t.Fatalf("mid-file short storage read: err=%v storage=%v", err, short.err)
	}
}

type shortReadStorage struct{ tg.Storage }

func (shortReadStorage) ReadRange(context.Context, tg.AccountID, tg.MessageRef, int64, int) ([]byte, error) {
	return []byte("abcd"), nil
}

func TestArchiveSnapshotDoesNotLockQueue(t *testing.T) {
	d, _ := performanceDrive(t)
	s := d.s
	s.config = &config.Config{DataDir: t.TempDir()}
	stop := s.startArchives(http.NewServeMux())
	defer stop()
	// Force the snapshot insert to fail after waiting for the only connection.
	if _, err := s.db.Exec("DROP TABLE archive_jobs"); err != nil {
		t.Fatal(err)
	}
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := s.db.Stats().WaitCount
	req := httptest.NewRequest("POST", "/api/archive/compress", nil)
	out := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.enqueueArchive(out, req, archiveJob{ID: "test", Created: time.Now(), Kind: "compress", State: "queued"}, archiveRequest{})
	}()
	deadline := time.Now().Add(time.Second)
	for s.db.Stats().WaitCount == before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if s.db.Stats().WaitCount == before {
		t.Fatal("no database write attempted")
	}
	if !s.archives.mu.TryLock() {
		t.Error("queue locked while writing snapshot")
	} else {
		s.archives.mu.Unlock()
	}
	conn.Close()
	<-done
	if out.Code != 500 || len(s.archives.active) != 0 {
		t.Fatal(out.Code, len(s.archives.active))
	}
}
