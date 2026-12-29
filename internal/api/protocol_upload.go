package api

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const maxUploadSize = 8 << 40

// put runs a single-body protocol upload through the same durable chunk and
// media publication pipeline as the resumable HTTP API.
func (d protocolDrive) put(ctx context.Context, req uploadRequest, body io.Reader, readDeadline func()) (bool, error) {
	if err := d.s.acquireUploadSlot(ctx, d.owner); err != nil {
		return false, err
	}
	defer d.s.releaseUploadSlot(d.owner)
	_, replaced, err := d.uploadWhole(ctx, req, body, readDeadline)
	return replaced, err
}

// uploadWhole requires the caller to hold an upload slot, including while
// buffering a bounded editor request. Empty files complete in beginUpload. It
// ignores body when req.staged is set; a staged request has no verify.
func (d protocolDrive) uploadWhole(ctx context.Context, req uploadRequest, body io.Reader, readDeadline func()) (*node, bool, error) {
	req.streamOwner = d.s.streamOwner
	if task := req.telegramImport; task != nil {
		req.streamOwner = task.lease()
	}
	u, _, completed, err := d.s.beginUpload(ctx, d.owner, req)
	if err != nil || u.ID == 0 {
		return &completed, u.Replace != nil, err
	}
	release, err := d.s.lockUpload(ctx, u.ID, true)
	if err != nil {
		return nil, false, err
	}
	defer release()
	done := false
	defer func() {
		if !done {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := d.s.cancelUploadLocked(cleanup, u.Owner, u.ID); err != nil {
				slog.WarnContext(cleanup, "unable to cancel protocol upload", "upload_id", u.ID)
			} else if len(u.createdDirs) != 0 {
				if err := d.removeCreatedDirs(cleanup, u.createdDirs); err != nil {
					slog.WarnContext(cleanup, "unable to remove directories of a failed upload", "upload_id", u.ID)
				}
			}
		}
	}()
	current, err := d.s.uploadByID(ctx, u.Owner, u.ID)
	if err != nil {
		return nil, false, err
	}
	if current.State != "uploading" {
		return nil, false, errPrecondition
	}
	parts, err := d.s.uploadParts(ctx, u.ID)
	if err != nil {
		return nil, false, err
	}
	if task := req.telegramImport; task != nil {
		var copied bool
		if !u.Encrypted && len(parts) == 1 {
			copied, err = d.copyImport(ctx, u, &parts[0], task)
			if err != nil {
				return nil, false, err
			}
		}
		if copied {
			parts = nil // Already posted. Finalize using the durable part record.
		} else {
			reader, stop := d.s.streamImport(ctx, task)
			defer stop()
			body = reader
		}
	}
	// A whole-body stream has no client-visible chunk acknowledgements and is
	// cancelled on failure, so each part streams in one pipelined request:
	// pieces stay in flight across chunk boundaries and the part keeps its
	// account admission throughout.
	// With a body digest to verify, every part is posted only after the
	// whole body passed it, so a corrupt request never reaches the channel.
	if req.staged != nil {
		if err := d.uploadStaged(ctx, u, parts, req.staged, readDeadline); err != nil {
			return nil, false, err
		}
		parts = nil
	}
	for i := range parts {
		p := &parts[i]
		// Between two parts nothing is lost by waiting for an account. Once a
		// part has read from body, it cannot start over.
		if err := waitForAccount(ctx, func(err error) bool { return noRoute(err) && p.ConfirmedPieces == 0 }, func() error {
			return d.s.streamChunk(ctx, u, p, len(parts), d.username, 0, p.Size, body, readDeadline, req.verify == nil)
		}); err != nil {
			return nil, false, err
		}
	}
	if req.verify != nil {
		etag, err := req.verify()
		if err != nil {
			return nil, false, err
		}
		if etag != "" {
			if _, err := d.s.db.ExecContext(ctx, d.s.db.Rebind("UPDATE upload_sessions SET s3_etag = ? WHERE id = ?"), etag, u.ID); err != nil {
				return nil, false, err
			}
			u.S3ETag = etag
		}
		for i := range parts {
			if err := d.s.publishStreamedPart(ctx, u, &parts[i], len(parts), d.username); err != nil {
				return nil, false, err
			}
		}
	}
	if req.telegramImport != nil && body != nil {
		// A successful stream must end at the advertised size. Propagate
		// downloader errors delivered with the final bytes before publication.
		var extra [1]byte
		if n, err := body.Read(extra[:]); n != 0 || err != io.EOF {
			if err == nil || err == io.EOF {
				err = errChunkBody
			}
			return nil, false, err
		}
	}
	n, err := d.s.finishUpload(ctx, u)
	if err == nil && n == nil {
		err = io.ErrUnexpectedEOF
	}
	done = err == nil
	return n, u.Replace != nil, err
}

// stagedBody is a complete file on disk. Sections can be read concurrently.
type stagedBody interface {
	section(off, n int64) io.Reader
}

// uploadStaged sends the parts of a staged file, several at once while there
// are free upload slots: a bot uploads no faster with more pieces in flight,
// so only parts on different accounts add speed. The caller's slot carries the
// first worker, and each further worker holds a slot of its own. When no part
// is on its way and none finds an account, the first worker waits for one.
func (d protocolDrive) uploadStaged(ctx context.Context, u upload, parts []uploadPart, body stagedBody, progress func()) error {
	count := len(parts)
	unstarted := func(err error) bool {
		return noRoute(err) && !slices.ContainsFunc(parts, func(p uploadPart) bool { return p.Message == nil && p.ConfirmedPieces > 0 })
	}
	return waitForAccount(ctx, unstarted, func() error {
		parts = slices.DeleteFunc(parts, func(p uploadPart) bool { return p.Message != nil })
		return sendParts(ctx, parts, func(ctx context.Context) (func(), bool) {
			return func() { d.s.releaseUploadSlot(d.owner) }, d.s.extraUploadSlot(ctx, d.owner)
		}, func(ctx context.Context, p *uploadPart) error {
			return d.s.streamChunk(ctx, u, p, count, d.username, 0, p.Size, body.section(p.Offset, p.Size), progress, true)
		})
	})
}

// sendParts calls send for every part from the calling goroutine and from as
// many more as admit allows. A part that found no route and sent nothing yet is
// left to a worker whose own part ends; it fails the upload once no other part
// is on its way. Any other error stops all workers, and the first one is
// returned.
func sendParts(ctx context.Context, parts []uploadPart, admit func(context.Context) (release func(), ok bool), send func(context.Context, *uploadPart) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu      sync.Mutex
		queue   = make([]*uploadPart, len(parts))
		running = 1
		sent    int
		failed  error
	)
	for i := range parts {
		queue[i] = &parts[i]
	}
	work := func() {
		mu.Lock()
		defer mu.Unlock()
		defer func() { running-- }()
		for failed == nil && len(queue) > 0 {
			p, before := queue[0], sent
			queue = queue[1:]
			mu.Unlock()
			err := send(ctx, p)
			mu.Lock()
			unsent := noRoute(err) && p.ConfirmedPieces == 0
			switch {
			case err == nil:
				sent++
			case failed != nil:
				return
			case unsent && running > 1:
				queue = append(queue, p)
				return
			case unsent && sent > before:
				// The last other worker finished meanwhile and freed its account.
				queue = append(queue, p)
			default:
				failed = err
				cancel()
			}
		}
	}
	var extra sync.WaitGroup
	for range len(parts) - 1 {
		release, ok := admit(ctx)
		if !ok {
			break
		}
		mu.Lock()
		running++
		mu.Unlock()
		extra.Go(func() {
			defer release()
			work()
		})
	}
	work()
	extra.Wait()
	return failed
}
