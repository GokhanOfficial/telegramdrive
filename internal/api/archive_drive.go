package api

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	arc "github.com/GokhanOfficial/telegramdrive/internal/archive"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
)

func (d protocolDrive) stageArchive(ctx context.Context, r io.Reader) (*stagedUpload, error) {
	l := d.s.archives.limits
	if os.MkdirAll(l.SpoolDir, 0700) != nil {
		return nil, arc.Disk
	}
	spool := uploadSpool{config: config.SpoolConfig{Enabled: true, Dir: l.SpoolDir, MaxBytes: l.MaxDiskBytes}}
	f, e := spool.stage(ctx, r, l.MaxDiskBytes, false, func() {})
	if e != nil {
		return nil, archiveError(e)
	}
	return f, nil
}

// publishBackoff is the first pause between two attempts to publish an extracted
// file. It doubles from one to the next.
var publishBackoff = 250 * time.Millisecond

// archivePublishWaitLimit bounds how long publishing one file waits for upload
// slots and accounts. Archive jobs run one at a time for all users, so a job
// must not wait for a daily quota to reset.
var archivePublishWaitLimit = 10 * time.Minute

func (d protocolDrive) publish(ctx context.Context, f *stagedUpload, parent int64, name string, modified time.Time) (*node, error) {
	defer f.release()
	if modified.IsZero() {
		modified = time.Now().UTC()
	}
	req := uploadRequest{name: name, size: f.size, parent: parent, mtime: modified, conflict: "keep_both", staged: f}
	attempt, busy := 0, 0
	left := archivePublishWaitLimit
	for {
		started := time.Now()
		n, e := d.publishOnce(ctx, req)
		if e == nil {
			return n, nil
		}
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		// A job has no client to report a pause to. Waiting for a slot or an
		// account is not a failure, so it does not use up the attempts.
		wait, waiting := accountWait(e)
		switch {
		case errors.Is(e, errQuota) || errors.Is(e, errKeyLocked) || archiveError(e) == arc.Invalid:
			return nil, archiveError(e)
		case errors.Is(e, errUploadBusy):
			wait, waiting = min(publishBackoff<<min(busy, 5), 5*time.Second), true
			busy++
		case waiting:
		case attempt >= 2:
			return nil, archiveError(e)
		default:
			wait = publishBackoff << attempt
			attempt++
		}
		if waiting {
			// The attempt has waited for accounts too, up to accountWaitLimit
			// for the step it failed at. The rest of its time was progress.
			left -= min(time.Since(started), accountWaitLimit)
			if wait > left {
				return nil, archiveError(e)
			}
			left -= wait
		}
		if pause(ctx, wait) != nil {
			return nil, context.Cause(ctx)
		}
	}
}

// publishOnce holds an upload slot for one attempt only.
func (d protocolDrive) publishOnce(ctx context.Context, req uploadRequest) (*node, error) {
	if e := d.s.acquireUploadSlot(ctx, d.owner); e != nil {
		return nil, e
	}
	defer d.s.releaseUploadSlot(d.owner)
	n, _, e := d.uploadWhole(ctx, req, nil, func() {})
	return n, e
}

func (d protocolDrive) folder(ctx context.Context, parent int64, name string) (n node, e error) {
	e = d.change(ctx, func(tx *sql.Tx) error {
		unique, err := d.s.uniqueName(ctx, tx, d.owner, parent, name, false)
		if err != nil {
			return err
		}
		n, _, err = d.s.makeDirectory(ctx, tx, d.owner, parent, unique, false)
		return err
	})
	return
}

type volumeReader struct {
	mu      sync.Mutex
	ctx     context.Context
	drive   protocolDrive
	meter   *archiveStorage
	id      int64
	current *archiveReaderAt
	err     error
}

type readAtFunc func([]byte, int64) (int, error)

func (f readAtFunc) ReadAt(p []byte, o int64) (int, error) { return f(p, o) }

// Retain just one download window even when a split archive has many parts.
func (v *volumeReader) reader(id int64) io.ReaderAt {
	return readAtFunc(func(p []byte, o int64) (int, error) {
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.ctx.Err() != nil {
			return 0, context.Cause(v.ctx)
		}
		if v.id != id {
			_, r, e := v.drive.s.openDownload(v.ctx, v.drive.owner, id)
			if e != nil {
				v.err = archiveError(e)
				return 0, v.err
			}
			r.storage = v.meter
			v.close()
			v.current = &archiveReaderAt{reader: r, budget: noReadBudget}
			v.id = id
		}
		n, e := v.current.ReadAt(p, o)
		eofAtEnd := errors.Is(e, io.EOF) || (errors.Is(e, io.ErrUnexpectedEOF) && o+int64(n) >= v.current.reader.size)
		if e != nil && !eofAtEnd {
			v.err = unavailable
		}
		return n, e
	})
}

// close wipes the buffers of the open volume. The caller holds v.mu.
func (v *volumeReader) close() {
	if v.current != nil {
		_ = v.current.reader.Close()
	}
	v.current, v.id = nil, 0
}

// Read only names and sizes while finding sibling volumes. Avoid loading the
// metadata and file parts of every unrelated node in a large directory.
func (d protocolDrive) archiveVolumes(ctx context.Context, n node) (string, arc.Volumes, error) {
	selected := arc.Volume{ID: n.ID, Name: n.Name, Size: n.Size}
	parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
	rows, e := d.s.db.QueryContext(ctx, d.s.db.Rebind(`SELECT id,name,size FROM nodes WHERE user_id=? AND COALESCE(parent_id,0)=? AND kind='file' AND trashed_at IS NULL`), d.owner, parent)
	if e != nil {
		return "", nil, e
	}
	defer rows.Close()
	var siblings arc.Volumes
	matches := arc.SiblingMatcher(n.Name)
	for rows.Next() {
		var v arc.Volume
		if e = rows.Scan(&v.ID, &v.Name, &v.Size); e != nil {
			return "", nil, e
		}
		if matches(v.Name) {
			siblings = append(siblings, v)
		}
	}
	if e = rows.Err(); e != nil {
		return "", nil, e
	}
	return arc.Resolve(selected, siblings)
}

func (d protocolDrive) extract(ctx context.Context, req archiveRequest, j *archiveJob) (arc.Info, error) {
	id, _ := strconv.ParseInt(req.Node, 10, 64)
	n, e := d.s.activeNode(ctx, d.s.db, d.owner, id)
	if e != nil {
		return arc.Info{}, e
	}
	parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
	if _, _, e = d.s.ancestors(ctx, d.s.db, d.owner, parent); e != nil {
		return arc.Info{}, e
	}
	meter := &archiveStorage{Storage: d.s.storage}
	defer func() { d.s.recordBandwidth(context.WithoutCancel(ctx), d.owner, 0, meter.bytes.Load()) }()
	vr := volumeReader{ctx: ctx, drive: d, meter: meter}
	base, vols, e := d.archiveVolumes(ctx, n)
	if e != nil {
		return arc.Info{}, e
	}
	for i := range vols {
		vid, _ := strconv.ParseInt(vols[i].ID, 10, 64)
		vols[i].ReaderAt = vr.reader(vid)
	}
	dirs := map[string]int64{}
	begin := func(info arc.Info) error {
		// Persist the target in its creation transaction so crash recovery can
		// always find a partial extraction.
		e := d.change(ctx, func(tx *sql.Tx) error {
			unique, err := d.s.uniqueName(ctx, tx, d.owner, parent, base, false)
			if err != nil {
				return err
			}
			folder, _, err := d.s.makeDirectory(ctx, tx, d.owner, parent, unique, false)
			if err != nil {
				return err
			}
			dirs[""] = nodeID(folder)
			j.Target = &folder.ID
			j.Name = &folder.Name
			j.Parent = *n.Parent
			j.Count = &info.Files
			j.Total = &info.Total
			return d.writeSnapshot(ctx, tx, j)
		})
		if e != nil {
			j.Target = nil
			j.Name = nil
			return archiveError(e)
		}
		return nil
	}
	var visit arc.Visit
	if j != nil {
		visit = func(a arc.Entry, r io.Reader) error {
			if a.Skip {
				j.Skipped++
				return d.saveArchive(j)
			}
			parts := strings.Split(a.Name, "/")
			dir := dirs[""]
			prefix := ""
			for i, part := range parts {
				prefix = path.Join(prefix, part)
				if !a.Dir && i == len(parts)-1 {
					break
				}
				if dirs[prefix] == 0 {
					child, e := d.folder(ctx, dir, part)
					if e != nil {
						return archiveError(e)
					}
					dirs[prefix] = nodeID(child)
				}
				dir = dirs[prefix]
			}
			if a.Dir {
				return nil
			}
			f, e := d.stageArchive(ctx, r)
			if e != nil {
				return e
			}
			if _, e = d.publish(ctx, f, dir, path.Base(a.Name), a.Modified); e != nil {
				return e
			}
			j.Done++
			j.Bytes += a.Size
			return d.saveArchive(j)
		}
	}
	info, e := arc.Walk(ctx, vols, d.limits(), req.Password, begin, visit)
	vr.mu.Lock()
	defer vr.mu.Unlock()
	vr.close()
	if vr.err != nil {
		return info, vr.err
	}
	return info, e
}

type archiveItem struct {
	n    node
	name string
}

func (d protocolDrive) selection(ctx context.Context, req archiveRequest, j *archiveJob) ([]archiveItem, error) {
	if len(req.IDs) == 0 || len(req.IDs) > 500 {
		return nil, &arc.Error{Code: "invalid_selection", Message: "Select 1 to 500 items"}
	}
	parent, e := strconv.ParseInt(req.Parent, 10, 64)
	if e != nil || parent < 0 {
		return nil, &arc.Error{Code: "invalid_id", Message: "Invalid parent ID"}
	}
	if _, _, e = d.s.ancestors(ctx, d.s.db, d.owner, parent); e != nil {
		return nil, e
	}
	l := d.s.archives.limits
	var count, dirs, total int64
	var items []archiveItem
	escape := strings.NewReplacer("%", "%25", "\\", "%5C", ":", "%3A")
	var add func(node, string) error
	add = func(n node, name string) error {
		if strings.Count(name, "/") >= 64 {
			return arc.Invalid
		}
		items = append(items, archiveItem{n, name})
		if n.Kind == "dir" {
			dirs++
			if dirs > l.MaxEntries {
				return arc.Entries
			}
			return d.walkChildren(ctx, nodeID(n), func(child node) error { return add(child, name+"/"+escape.Replace(child.Name)) })
		}
		count++
		if count > l.MaxEntries {
			return arc.Entries
		}
		if n.Size > l.MaxTotalBytes-total {
			return arc.Total
		}
		total += n.Size
		return nil
	}
	taken := map[string]bool{}
	for _, raw := range req.IDs {
		id, e := strconv.ParseInt(raw, 10, 64)
		if e != nil || id < 1 {
			return nil, &arc.Error{Code: "invalid_id", Message: "Invalid node ID"}
		}
		n, e := d.s.activeNode(ctx, d.s.db, d.owner, id)
		if e != nil {
			return nil, e
		}
		p, _ := strconv.ParseInt(*n.Parent, 10, 64)
		if _, _, e = d.s.ancestors(ctx, d.s.db, d.owner, p); e != nil {
			return nil, e
		}
		name := n.Name
		for i := 1; taken[name]; i++ {
			ext := path.Ext(n.Name)
			name = strings.TrimSuffix(n.Name, ext) + " (" + strconv.Itoa(i) + ")" + ext
		}
		taken[name] = true
		if e = add(n, escape.Replace(name)); e != nil {
			return nil, e
		}
	}
	j.Count = &count
	j.Total = &total
	return items, nil
}

func (d protocolDrive) compress(ctx context.Context, req archiveRequest, j *archiveJob) error {
	if d.limits().MaxMemoryBytes <= 8<<20 {
		return arc.Memory
	}
	items, e := d.selection(ctx, req, j)
	if e != nil {
		return e
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recover() != nil {
				pw.CloseWithError(arc.Invalid)
			}
		}()
		pw.CloseWithError(d.writeArchive(ctx, pw, items, j))
	}()
	f, e := d.stageArchive(ctx, pr)
	pr.Close()
	<-done
	if e != nil {
		return e
	}
	parent, _ := strconv.ParseInt(req.Parent, 10, 64)
	n, e := d.publish(ctx, f, parent, req.Name, time.Now().UTC())
	if e != nil {
		return e
	}
	j.Target = &n.ID
	j.Name = &n.Name
	return nil
}

func (d protocolDrive) writeArchive(ctx context.Context, w io.Writer, items []archiveItem, j *archiveJob) error {
	z := zip.NewWriter(w)
	meter := &archiveStorage{Storage: d.s.storage}
	defer func() { d.s.recordBandwidth(context.WithoutCancel(ctx), d.owner, 0, meter.bytes.Load()) }()
	for _, item := range items {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if item.n.Kind == "file" {
			if e := d.addArchiveFile(ctx, z, item, meter); e != nil {
				return archiveError(e)
			}
			j.Done++
			j.Bytes += item.n.Size
			if e := d.saveArchive(j); e != nil {
				return e
			}
		} else if e := arc.Add(z, item.name, item.n.Modified, nil); e != nil {
			return archiveError(e)
		}
	}
	return z.Close()
}

func (d protocolDrive) addArchiveFile(ctx context.Context, z *zip.Writer, item archiveItem, meter *archiveStorage) error {
	n, r, e := d.s.openDownload(ctx, d.owner, nodeID(item.n))
	if e != nil {
		return e
	}
	defer r.Close()
	if n.Size != item.n.Size {
		return unavailable
	}
	r.storage = meter
	if e = d.s.enablePrefetch(ctx, r); e != nil {
		return e
	}
	return arc.Add(z, item.name, item.n.Modified, r)
}
