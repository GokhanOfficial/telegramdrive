package api

import (
	"context"
	"io"
	"log/slog"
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
// buffering a bounded editor request. Empty files complete in beginUpload.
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
			reader, stop := task.stream(ctx)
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
	for i := range parts {
		p := &parts[i]
		if err := d.s.streamChunk(ctx, u, p, len(parts), d.username, 0, p.Size, body, readDeadline, req.verify == nil); err != nil {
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
