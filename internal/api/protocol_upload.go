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
	if err := d.s.acquireUploadSlot(ctx); err != nil {
		return false, err
	}
	defer d.s.releaseUploadSlot()
	req.streamOwner = d.s.streamOwner
	u, _, _, err := d.s.beginUpload(ctx, d.owner, req)
	if err != nil || u.ID == 0 {
		return u.Replace != nil, err
	}
	release, err := d.s.lockUpload(ctx, u.ID, true)
	if err != nil {
		return false, err
	}
	defer release()
	done := false
	defer func() {
		if !done {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := d.s.cancelUploadLocked(cleanup, u.Owner, u.ID); err != nil {
				slog.WarnContext(cleanup, "unable to cancel protocol upload", "upload_id", u.ID)
			}
		}
	}()
	current, err := d.s.uploadByID(ctx, u.Owner, u.ID)
	if err != nil {
		return false, err
	}
	if current.State != "uploading" {
		return false, errPrecondition
	}
	parts, err := d.s.uploadParts(ctx, u.ID)
	if err != nil {
		return false, err
	}
	for i := range parts {
		p := &parts[i]
		for start := int64(0); start < p.Size; {
			end := min(p.Size, start+u.chunkSize())
			if err := d.s.storeChunk(ctx, u, p, len(parts), d.username, start, end, body, readDeadline); err != nil {
				return false, err
			}
			start = end
		}
	}
	n, err := d.s.finishUpload(ctx, u)
	if err == nil && n == nil {
		err = io.ErrUnexpectedEOF
	}
	done = err == nil
	return u.Replace != nil, err
}
