package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"time"

	arc "github.com/GokhanOfficial/telegramdrive/internal/archive"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

type archiveJob struct {
	ID       string     `json:"id"`
	Kind     string     `json:"kind"`
	State    string     `json:"state"`
	Source   string     `json:"source_name"`
	Target   *string    `json:"target_id"`
	Name     *string    `json:"target_name"`
	Parent   string     `json:"parent_id"`
	Done     int64      `json:"entries_done"`
	Count    *int64     `json:"entries_total"`
	Skipped  int64      `json:"entries_skipped"`
	Bytes    int64      `json:"bytes_done"`
	Total    *int64     `json:"bytes_total"`
	Error    *arc.Error `json:"error"`
	Created  time.Time  `json:"created_at"`
	Updated  time.Time  `json:"updated_at"`
	Finished *time.Time `json:"finished_at"`
}

type archiveRequest struct {
	Node     string   `json:"node_id"`
	Password string   `json:"password"`
	IDs      []string `json:"ids"`
	Parent   string   `json:"parent_id"`
	Name     string   `json:"name"`
}

type archiveActive struct {
	stop  context.CancelCauseFunc
	owner int64
}

const (
	archiveUserLimit  = 5
	archiveGlobalCap  = 128
	archiveGrace      = 3 * time.Minute
	archiveHeartbeat  = 30 * time.Second
	archiveSweepEvery = time.Minute
	// archiveMemoryMargin is kept free below the runtime memory limit when
	// sizing decoder budgets.
	archiveMemoryMargin = 128 << 20
)

// Injectable for tests.
var (
	archiveMemoryLimit = func() int64 { return debug.SetMemoryLimit(-1) }
	archiveHeap        = heapBytes
)

type archiveQueue struct {
	mu     sync.Mutex
	active map[string]archiveActive
	wg     sync.WaitGroup
	closed bool
	limits config.ArchiveConfig
}

var interrupted = &arc.Error{Code: "interrupted", Message: "Archive job interrupted by shutdown"}
var canceled = &arc.Error{Code: "canceled", Message: "Archive job canceled"}
var unavailable = &arc.Error{Code: "storage_unavailable", Message: "Storage unavailable"}

func archiveError(e error) *arc.Error {
	var a *arc.Error
	switch {
	case errors.As(e, &a):
		return a
	case errors.Is(e, errKeyLocked):
		return &arc.Error{Code: "key_locked", Message: "The master key is locked"}
	case errors.Is(e, errQuota):
		return &arc.Error{Code: "quota_exceeded", Message: "Quota exceeded"}
	case errors.Is(e, errSpoolFull), errors.Is(e, errSpoolIO), errors.Is(e, errStageSize):
		return arc.Disk
	case errors.Is(e, errUploadBusy), noRoute(e), errors.As(e, new(tg.FloodWait)), telegramTransient(e):
		return unavailable
	case errors.Is(e, caption.ErrNameInvalid), errors.Is(e, caption.ErrPathInvalid), errors.Is(e, caption.ErrPathTooLong):
		return arc.Invalid
	case errors.Is(e, sql.ErrNoRows):
		return &arc.Error{Code: "not_found", Message: "Resource not found"}
	}
	return unavailable
}

func archiveFailure(w http.ResponseWriter, e error) {
	a := archiveError(e)
	status := 422
	switch a.Code {
	case "not_found":
		status = 404
	case "key_locked":
		status = 423
	case "storage_unavailable":
		status = 503
	case "archive_busy":
		status = http.StatusTooManyRequests
	case "invalid_selection", "invalid_id", "invalid_name":
		status = 400
	}
	problem(w, status, a.Code, a.Message)
}

func (s *server) startArchives(m *http.ServeMux) func() {
	q := &s.archives
	s.archiveSlot = make(chan struct{}, 1)
	s.inspectSlot = make(chan struct{}, 1)
	q.active = make(map[string]archiveActive)
	q.limits = s.config.Archive
	if q.limits == (config.ArchiveConfig{}) {
		q.limits = config.ArchiveConfig{MaxEntries: 10000, MaxDiskBytes: 10 << 30, MaxMemoryBytes: 1 << 30, MaxTotalBytes: 50 << 30, MaxRatio: 200}
	}
	if q.limits.SpoolDir == "" {
		q.limits.SpoolDir = filepath.Join(s.config.DataDir, "archive-spool")
	}
	for _, op := range []string{"inspect", "extract", "compress"} {
		m.HandleFunc("POST /api/archive/"+op, s.authenticated(s.startArchive))
	}
	for _, route := range []string{"GET /api/archive/jobs", "GET /api/archive/jobs/{id}", "POST /api/archive/jobs/{id}/cancel", "DELETE /api/archive/jobs/{id}"} {
		m.HandleFunc(route, s.authenticated(s.archiveStatus))
	}
	s.interruptArchives()
	quit := make(chan struct{})
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		tick := time.NewTicker(archiveSweepEvery)
		defer tick.Stop()
		for {
			select {
			case <-quit:
				return
			case <-tick.C:
				s.interruptArchives()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(quit) })
		<-swept
		q.mu.Lock()
		q.closed = true
		for _, a := range q.active {
			a.stop(interrupted)
		}
		q.mu.Unlock()
		q.wg.Wait()
	}
}

// interruptArchives reclaims unfinished jobs whose snapshot has not been
// refreshed within the grace window. Live workers heartbeat, so only jobs of
// a crashed or restarted instance qualify; jobs owned by this process never do.
func (s *server) interruptArchives() {
	ctx := context.Background()
	rows, e := s.db.QueryContext(ctx, "SELECT user_id,result FROM archive_jobs WHERE state IN ('running','queued')")
	if e != nil {
		return
	}
	type pending struct {
		owner int64
		j     archiveJob
	}
	var jobs []pending
	for rows.Next() {
		var p pending
		var raw string
		if rows.Scan(&p.owner, &raw) == nil && json.Unmarshal([]byte(raw), &p.j) == nil && time.Since(p.j.Updated) > archiveGrace {
			jobs = append(jobs, p)
		}
	}
	rows.Close()
	for _, p := range jobs {
		s.archives.mu.Lock()
		_, mine := s.archives.active[p.j.ID]
		s.archives.mu.Unlock()
		if mine {
			continue
		}
		d := protocolDrive{s: s, owner: p.owner}
		d.finishArchive(&p.j, interrupted)
	}
}

func (d protocolDrive) saveArchive(j *archiveJob) error {
	return d.writeSnapshot(context.Background(), d.s.db, j)
}

type archiveExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (d protocolDrive) writeSnapshot(ctx context.Context, q archiveExecer, j *archiveJob) error {
	j.Updated = time.Now().UTC()
	raw, e := json.Marshal(j)
	if e != nil {
		return e
	}
	_, e = q.ExecContext(ctx, d.s.db.Rebind(`INSERT INTO archive_jobs(id,user_id,created_at,state,result) VALUES(?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET state=excluded.state,result=excluded.result`), j.ID, d.owner, j.Created, j.State, string(raw))
	return e
}

func (d protocolDrive) finishArchive(j *archiveJob, e error) {
	j.State = "succeeded"
	if e != nil {
		j.State = "failed"
		j.Error = archiveError(e)
		if j.Error == canceled {
			j.State = "canceled"
		}
		if j.Target != nil && j.Kind == "extract" {
			id, _ := strconv.ParseInt(*j.Target, 10, 64)
			ctx := context.Background()
			if err := d.change(ctx, func(tx *sql.Tx) error { return d.s.trashTree(ctx, tx, d.owner, id, time.Now().UTC()) }); err != nil {
				j.Error = unavailable
			}
		}
	}
	now := time.Now().UTC()
	j.Finished = &now
	for i := range 3 {
		if d.saveArchive(j) == nil {
			break
		}
		time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
	}
}

func (s *server) archiveStatus(w http.ResponseWriter, r *http.Request, u user, _ string) {
	ctx := r.Context()
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	id := r.PathValue("id")
	if id == "" {
		rows, e := s.db.QueryContext(ctx, s.db.Rebind("SELECT result FROM archive_jobs WHERE user_id=? ORDER BY created_at DESC LIMIT 50"), owner)
		if e != nil {
			failed(w, r, e)
			return
		}
		defer rows.Close()
		jobs := []json.RawMessage{}
		for rows.Next() {
			var raw string
			if e = rows.Scan(&raw); e != nil {
				failed(w, r, e)
				return
			}
			jobs = append(jobs, json.RawMessage(raw))
		}
		if e = rows.Err(); e != nil {
			failed(w, r, e)
			return
		}
		respond(w, 200, map[string]any{"jobs": jobs})
		return
	}
	var raw string
	var j archiveJob
	e := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT result FROM archive_jobs WHERE id=? AND user_id=?"), id, owner).Scan(&raw)
	if e == nil {
		e = json.Unmarshal([]byte(raw), &j)
	}
	if e != nil {
		failed(w, r, e)
		return
	}
	switch r.Method {
	case "DELETE":
		if j.Finished == nil {
			problem(w, 409, "job_active", "Archive job is active")
			return
		}
		if _, e = s.db.ExecContext(ctx, s.db.Rebind("DELETE FROM archive_jobs WHERE id=? AND user_id=?"), id, owner); e != nil {
			failed(w, r, e)
			return
		}
		w.WriteHeader(204)
	case "POST":
		q := &s.archives
		q.mu.Lock()
		if a, ok := q.active[id]; ok {
			a.stop(canceled)
		}
		q.mu.Unlock()
		respond(w, 200, map[string]any{"job": j})
	default:
		respond(w, 200, j)
	}
}

func (s *server) startArchive(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var req archiveRequest
	if !decode(w, r, &req) {
		return
	}
	ctx := r.Context()
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	d := protocolDrive{s, owner, u.Username}
	q := &s.archives
	j := archiveJob{ID: rand.Text(), Kind: filepath.Base(r.URL.Path), State: "queued", Created: time.Now().UTC()}
	if j.Kind == "compress" {
		if !strings.HasSuffix(strings.ToLower(req.Name), ".zip") {
			req.Name += ".zip"
		}
		if req.Name == ".zip" || caption.ValidateName(req.Name) != nil {
			problem(w, 400, "invalid_name", "Invalid ZIP name")
			return
		}
		j.Source = req.Name
		j.Parent = req.Parent
		if _, e := d.selection(ctx, req, &j); e != nil {
			archiveFailure(w, e)
			return
		}
	} else {
		id, e := strconv.ParseInt(req.Node, 10, 64)
		if e != nil || id < 1 {
			problem(w, 400, "invalid_id", "Invalid file ID")
			return
		}
		n, _, e := s.openDownload(ctx, owner, id)
		if e != nil {
			archiveFailure(w, e)
			return
		}
		j.Parent = *n.Parent
		j.Source = n.Name
		if j.Kind == "extract" {
			if _, _, e := d.archiveVolumes(ctx, n); e != nil {
				archiveFailure(w, e)
				return
			}
		}
		if j.Kind == "inspect" {
			select {
			case s.inspectSlot <- struct{}{}:
				defer func() { <-s.inspectSlot }()
			case <-ctx.Done():
				return
			}
			work, stop := context.WithCancelCause(ctx)
			defer stop(nil)
			watchArchiveMemory(work, stop, q.limits.MaxMemoryBytes)
			info, e := d.extract(work, req, nil)
			if cause := context.Cause(work); cause != nil {
				e = cause
			}
			if e != nil {
				archiveFailure(w, e)
				return
			}
			l := q.limits
			respond(w, 200, struct {
				arc.Info
				Limits map[string]int64 `json:"limits"`
			}{info, map[string]int64{"max_entries": l.MaxEntries, "max_total_bytes": l.MaxTotalBytes, "max_disk_bytes": l.MaxDiskBytes, "max_memory_bytes": l.MaxMemoryBytes}})
			return
		}
	}
	d.enqueueArchive(w, r, j, req)
}

func (d protocolDrive) enqueueArchive(w http.ResponseWriter, r *http.Request, j archiveJob, req archiveRequest) {
	q := &d.s.archives
	owner := d.owner
	q.mu.Lock()
	mine := 0
	for _, a := range q.active {
		if a.owner == owner {
			mine++
		}
	}
	if q.closed || len(q.active) >= archiveGlobalCap {
		q.mu.Unlock()
		archiveFailure(w, unavailable)
		return
	}
	if mine >= archiveUserLimit {
		q.mu.Unlock()
		problem(w, http.StatusTooManyRequests, "archive_queue_full", "Too many archive jobs are waiting. Wait for one to finish.")
		return
	}
	// Reserve both capacity and a shutdown reference before releasing
	// the queue lock. A failed insert must undo both reservations.
	work, stop := context.WithCancelCause(context.Background())
	q.active[j.ID] = archiveActive{stop, owner}
	q.wg.Add(1)
	q.mu.Unlock()
	if e := d.saveArchive(&j); e != nil {
		stop(nil)
		q.mu.Lock()
		delete(q.active, j.ID)
		q.mu.Unlock()
		q.wg.Done()
		failed(w, r, e)
		return
	}
	go d.runArchive(work, stop, j, req)
	respond(w, 202, map[string]any{"job": j})
}

func heapBytes() uint64 {
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samples)
	return samples[0].Value.Uint64()
}

func (d protocolDrive) runArchive(ctx context.Context, stop context.CancelCauseFunc, j archiveJob, req archiveRequest) {
	q := &d.s.archives
	var err error
	held := false
	var beat sync.WaitGroup
	beat.Add(1)
	go func() {
		defer beat.Done()
		d.heartbeat(ctx, j.ID)
	}()
	defer q.wg.Done()
	defer func() {
		if recover() != nil {
			err = arc.Invalid
		}
		if cause := context.Cause(ctx); cause != nil && (err != nil || j.Kind == "extract" || j.Target == nil) {
			err = cause
		}
		stop(nil)
		beat.Wait()
		q.mu.Lock()
		delete(q.active, j.ID)
		q.mu.Unlock()
		d.finishArchive(&j, err)
		if held {
			<-d.s.archiveSlot
		}
	}()
	select {
	case d.s.archiveSlot <- struct{}{}:
		held = true
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil {
		return
	}
	j.State = "running"
	if err = d.saveArchive(&j); err != nil {
		return
	}
	watchArchiveMemory(ctx, stop, q.limits.MaxMemoryBytes)
	if j.Kind == "compress" {
		err = d.compress(ctx, req, &j)
	} else {
		_, err = d.extract(ctx, req, &j)
	}
}

// heartbeat refreshes updated_at while the worker waits for the slot or sits in
// a long upload, so other instances do not reclaim the job. The compare-and-swap
// never overwrites a newer progress snapshot written by the worker.
func (d protocolDrive) heartbeat(ctx context.Context, id string) {
	tick := time.NewTicker(archiveHeartbeat)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			d.touchArchive(ctx, id)
		}
	}
}

func (d protocolDrive) touchArchive(ctx context.Context, id string) {
	var raw string
	var j archiveJob
	if d.s.db.QueryRowContext(ctx, d.s.db.Rebind("SELECT result FROM archive_jobs WHERE id=? AND user_id=? AND state IN ('queued','running')"), id, d.owner).Scan(&raw) != nil || json.Unmarshal([]byte(raw), &j) != nil {
		return
	}
	j.Updated = time.Now().UTC()
	next, e := json.Marshal(j)
	if e != nil {
		return
	}
	d.s.db.ExecContext(ctx, d.s.db.Rebind("UPDATE archive_jobs SET result=? WHERE id=? AND user_id=? AND result=?"), string(next), id, d.owner, raw)
}

// memoryBudget caps the decoder budget by the headroom left below the runtime
// memory limit so a warm heap cannot push the process into an OOM kill.
func memoryBudget(max int64) int64 {
	limit := archiveMemoryLimit()
	if limit <= 0 || limit >= math.MaxInt64 {
		return max
	}
	room := limit - int64(archiveHeap()) - archiveMemoryMargin
	if room < 0 {
		room = 0
	}
	return min(max, room)
}

func (d protocolDrive) limits() config.ArchiveConfig {
	l := d.s.archives.limits
	l.MaxMemoryBytes = memoryBudget(l.MaxMemoryBytes)
	return l
}

func watchArchiveMemory(ctx context.Context, stop context.CancelCauseFunc, limit int64) {
	baseline := heapBytes()
	go func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				heap := heapBytes()
				ceiling := archiveMemoryLimit()
				if heap > baseline+uint64(limit) || ceiling > 0 && ceiling < math.MaxInt64 && heap > uint64(ceiling/10*9) {
					stop(arc.Memory)
					return
				}
			}
		}
	}()
}
