package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
)

const editorLimit = 2 << 20

func (s *server) editContent(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid file ID")
		return
	}
	ctx := r.Context()
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	target, err := s.activeNode(ctx, s.db, owner, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	if target.Kind != "file" {
		problem(w, http.StatusBadRequest, "invalid_request", "Target must be a file")
		return
	}
	if values := r.Header.Values("X-TGD-Expected-Modified"); len(values) > 0 {
		expected, err := time.Parse(time.RFC3339Nano, values[0])
		if err != nil || len(values) != 1 {
			problem(w, http.StatusBadRequest, "invalid_request", "Invalid X-TGD-Expected-Modified timestamp")
			return
		}
		if !target.Modified.Equal(expected) {
			problem(w, http.StatusConflict, "edit_conflict", "File was modified elsewhere")
			return
		}
	}
	if err := s.acquireUploadSlot(ctx, owner); err != nil {
		if errors.Is(err, errUploadBusy) {
			w.Header().Set("Retry-After", "1")
			problem(w, http.StatusTooManyRequests, "upload_busy", "Upload concurrency limit reached")
		} else {
			failed(w, r, err)
		}
		return
	}
	defer s.releaseUploadSlot(owner)
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(time.Minute))
	body, err := io.ReadAll(io.LimitReader(r.Body, editorLimit+1))
	_ = controller.SetReadDeadline(time.Time{})
	defer s.recordBandwidth(ctx, owner, int64(len(body)), 0)
	if err != nil {
		problem(w, http.StatusBadRequest, "invalid_request", "Unable to read file content")
		return
	}
	if len(body) > editorLimit {
		problem(w, http.StatusRequestEntityTooLarge, "payload_too_large", "File exceeds the 2 MiB editor limit")
		return
	}
	d := protocolDrive{s: s, owner: owner, username: auth.Username}
	req := uploadRequest{edit: &target, size: int64(len(body)), mtime: time.Now().UTC()}
	saved, _, err := d.uploadWhole(ctx, req, bytes.NewReader(body), func() {})
	switch {
	case err == nil:
		respond(w, http.StatusOK, saved)
	case errors.Is(err, errPrecondition):
		problem(w, http.StatusConflict, "edit_conflict", "File was modified elsewhere")
	case errors.Is(err, errNameConflict):
		problem(w, http.StatusConflict, "name_conflict", "An item with this name already exists")
	case errors.Is(err, errQuota):
		problem(w, http.StatusRequestEntityTooLarge, "quota_exceeded", "User storage quota exceeded")
	case errors.Is(err, errSetupRequired), errors.Is(err, caption.ErrPathTooLong):
		uploadProblem(w, r, err)
	default:
		chunkError(w, r, err)
	}
}
