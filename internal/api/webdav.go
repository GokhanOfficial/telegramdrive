package api

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const (
	davRoot  = "/webdav"
	davAllow = "OPTIONS, PROPFIND, GET, HEAD, MKCOL, PUT, DELETE, MOVE, COPY"
)

var errDAVPath = errors.New("invalid WebDAV path")

func isDAVPath(path string) bool { return path == davRoot || strings.HasPrefix(path, davRoot+"/") }

func davPath(u *url.URL) ([]string, error) {
	raw := u.EscapedPath()
	if !isDAVPath(raw) {
		return nil, errDAVPath
	}
	relative := strings.TrimPrefix(raw, davRoot)
	if relative == "" || relative == "/" {
		return []string{}, nil
	}
	var names []string
	for segment := range strings.SplitSeq(strings.TrimSuffix(relative[1:], "/"), "/") {
		name, err := url.PathUnescape(segment)
		if err != nil {
			return nil, errDAVPath
		}
		names = append(names, name)
	}
	return names, validateProtocolPath(names)
}

func (s *server) webDAV(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("DAV", "1")
	w.Header().Set("Allow", davAllow)
	ctx := r.Context()
	username, password, _ := r.BasicAuth()
	drive, err := s.applicationUser(ctx, username, password)
	if errors.Is(err, sql.ErrNoRows) {
		w.Header().Set("WWW-Authenticate", `Basic realm="TelegramDrive", charset="UTF-8"`)
		http.Error(w, "Application password required", http.StatusUnauthorized)
		return
	}
	if err != nil {
		davError(w, r, err)
		return
	}
	path, err := davPath(r.URL)
	if err != nil {
		davError(w, r, err)
		return
	}
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusOK)
	case "PROPFIND":
		drive.propfind(w, r, path)
	case http.MethodGet, http.MethodHead:
		drive.davContent(w, r, path)
	case "MKCOL", http.MethodPut, http.MethodDelete, "MOVE", "COPY":
		if !davWriteAllowed(w, r) {
			return
		}
		drive.davWrite(w, r, path)
	default:
		http.Error(w, "Unsupported WebDAV method", http.StatusMethodNotAllowed)
	}
}

func davWriteAllowed(w http.ResponseWriter, r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) || (u.Scheme != "https" && u.Scheme != "http") {
			http.Error(w, "Cross-origin WebDAV writes are forbidden", http.StatusForbidden)
			return false
		}
	}
	// Reject unsupported write conditions rather than modifying data
	// despite a client precondition. Locks are outside this DAV endpoint.
	if r.Header.Get("If") != "" || r.Header.Get("If-Match") != "" || r.Header.Get("If-Unmodified-Since") != "" ||
		(r.Header.Get("If-None-Match") != "" && (r.Method != http.MethodPut || r.Header.Get("If-None-Match") != "*")) {
		http.Error(w, "Unsupported write precondition", http.StatusPreconditionFailed)
		return false
	}
	return true
}

func (d protocolDrive) davWrite(w http.ResponseWriter, r *http.Request, path []string) {
	ctx := r.Context()
	var err error
	status := http.StatusNoContent
	switch r.Method {
	case "MKCOL":
		if r.ContentLength != 0 {
			http.Error(w, "MKCOL with a body is unsupported", http.StatusUnsupportedMediaType)
			return
		}
		err = d.mkdir(ctx, path)
		if errors.Is(err, errNameConflict) {
			err = errCollection
		}
		status = http.StatusCreated
	case http.MethodDelete:
		err = d.remove(ctx, path)
	case http.MethodPut:
		d.davPut(w, r, path)
		return
	case "MOVE", "COPY":
		d.davTransfer(w, r, path)
		return
	}
	if err != nil {
		davError(w, r, err)
		return
	}
	w.WriteHeader(status)
}

func (d protocolDrive) davTransfer(w http.ResponseWriter, r *http.Request, path []string) {
	u, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil {
		davError(w, r, errDAVPath)
		return
	}
	if u.Host != "" || u.Scheme != "" {
		if !strings.EqualFold(u.Host, r.Host) || (u.Scheme != "http" && u.Scheme != "https") {
			http.Error(w, "Destination must be on this server", http.StatusBadGateway)
			return
		}
	}
	dest, err := davPath(u)
	if err != nil {
		davError(w, r, err)
		return
	}
	overwrite := true
	switch r.Header.Get("Overwrite") {
	case "F":
		overwrite = false
	case "", "T":
	default:
		http.Error(w, "Invalid Overwrite header", http.StatusBadRequest)
		return
	}
	depth := r.Header.Get("Depth")
	if depth != "" && depth != "infinity" && !(depth == "0" && r.Method == "COPY") {
		http.Error(w, "Invalid Depth header", http.StatusBadRequest)
		return
	}
	var replaced bool
	if r.Method == "COPY" {
		replaced, _, err = d.copy(r.Context(), path, dest, overwrite, depth == "0", false)
	} else {
		replaced, err = d.move(r.Context(), path, dest, overwrite)
	}
	if err != nil {
		davError(w, r, err)
		return
	}
	davWritten(w, replaced)
}

// davBodyTimeout is how long a PUT waits for the client's next segment.
var davBodyTimeout = time.Minute

func (d protocolDrive) davPut(w http.ResponseWriter, r *http.Request, path []string) {
	if len(path) == 0 {
		davError(w, r, errCollection)
		return
	}
	if r.Header.Get("Content-Range") != "" {
		http.Error(w, "Partial PUT is unsupported", http.StatusBadRequest)
		return
	}
	size := r.ContentLength
	if size > maxUploadSize {
		http.Error(w, "File exceeds the upload size limit", http.StatusRequestEntityTooLarge)
		return
	}
	meter := &uploadMeter{Reader: r.Body}
	defer func() { d.s.recordBandwidth(r.Context(), d.owner, meter.bytes, 0) }()
	var body io.Reader = meter
	var staged stagedBody
	controller := http.NewResponseController(w)
	defer controller.SetReadDeadline(time.Time{})
	deadline := func() { _ = controller.SetReadDeadline(time.Now().Add(davBodyTimeout)) }
	if size < 0 {
		file, err := d.s.spool.open(r.Context(), body, deadline)
		if err != nil {
			davError(w, r, err)
			return
		}
		defer file.release()
		size, staged = file.size, file
		// The client is done. From here net/http reads the connection to notice
		// a disconnect, and a deadline expiring under that read would cancel
		// the request while only Telegram is still busy.
		deadline = func() {}
		_ = controller.SetReadDeadline(time.Time{})
	}
	mtime := time.Now().UTC().Truncate(time.Second)
	if raw := r.Header.Get("X-OC-Mtime"); raw != "" {
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seconds < -62135596800 || seconds > 253402300799 {
			http.Error(w, "Invalid modification time", http.StatusBadRequest)
			return
		}
		mtime = time.Unix(seconds, 0).UTC()
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	replaced, err := d.put(r.Context(), uploadRequest{path: path, size: size, mtime: mtime, mime: contentType,
		overwrite: r.Header.Get("If-None-Match") != "*", staged: staged}, body, deadline)
	if err != nil {
		davError(w, r, err)
		return
	}
	if r.Header.Get("X-OC-Mtime") != "" {
		w.Header().Set("X-OC-Mtime", "accepted")
	}
	davWritten(w, replaced)
}

func davWritten(w http.ResponseWriter, replaced bool) {
	if replaced {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func davETag(n node) string { return `"` + n.UID + `"` }

func (d protocolDrive) davContent(w http.ResponseWriter, r *http.Request, path []string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	n, err := d.lookup(ctx, d.s.db, path)
	if err != nil {
		davError(w, r, err)
		return
	}
	if n.Kind == "dir" {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		davError(w, r, errCollection)
		return
	}
	reader := &downloadReader{size: n.Size}
	if r.Method == http.MethodGet {
		n, reader, err = d.s.openDownload(ctx, d.owner, nodeID(n))
		if err != nil {
			davError(w, r, err)
			return
		}
		defer func() { cancel(); reader.Close() }()
		if prefetchDownloadRange(r.Header.Get("Range"), n.Size) {
			if err := d.s.enablePrefetch(ctx, reader); err != nil {
				davError(w, r, err)
				return
			}
		}
	}
	contentType := n.MIME
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": n.Name}))
	w.Header().Set("ETag", davETag(n))
	d.s.serveFileContent(w, r, d.owner, n, reader)
}

func davError(w http.ResponseWriter, r *http.Request, err error) {
	var noAccount accounts.ErrNoAccount
	var flood tg.FloodWait
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "Resource not found", http.StatusNotFound)
	case clientReadTimeout(err):
		davLog(r, err, http.StatusRequestTimeout)
		http.Error(w, "Request body timed out", http.StatusRequestTimeout)
	case errors.Is(err, errDAVPath), errors.Is(err, caption.ErrNameInvalid), errors.Is(err, caption.ErrPathInvalid),
		errors.Is(err, caption.ErrPathTooLong), errors.Is(err, errChunkBody):
		http.Error(w, "Invalid WebDAV request", http.StatusBadRequest)
	case errors.Is(err, errCollection):
		http.Error(w, "Method is unavailable for this resource", http.StatusMethodNotAllowed)
	case errors.Is(err, errMissingParent), errors.Is(err, errNameConflict), errors.Is(err, errCycle),
		errors.Is(err, errSetupRequired), errors.Is(err, errCopyUnavailable):
		http.Error(w, "Resource conflict", http.StatusConflict)
	case errors.Is(err, errPrecondition):
		http.Error(w, "Destination precondition failed", http.StatusPreconditionFailed)
	case errors.Is(err, errSpoolDisabled):
		http.Error(w, "Content-Length is required unless the upload spool is enabled", http.StatusLengthRequired)
	case errors.Is(err, errQuota), errors.Is(err, errSpoolFull), errors.Is(err, errSpoolIO):
		http.Error(w, "Insufficient storage", http.StatusInsufficientStorage)
	case errors.Is(err, errKeyLocked):
		http.Error(w, "Master key is locked", http.StatusLocked)
	case errors.Is(err, errCopyPending):
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Telegram copy is queued for retry", http.StatusServiceUnavailable)
	case errors.As(err, &noAccount):
		if noAccount.RetryAt.After(time.Now()) {
			w.Header().Set("Retry-After", strconv.FormatInt(int64(time.Until(noAccount.RetryAt).Seconds())+1, 10))
		}
		http.Error(w, "No Telegram account is currently available", http.StatusTooManyRequests)
	case errors.As(err, &flood):
		w.Header().Set("Retry-After", strconv.Itoa(flood.Seconds))
		http.Error(w, "Telegram asked for a pause", http.StatusTooManyRequests)
	case errors.Is(err, errSpoolBusy), errors.Is(err, errUploadBusy), errors.Is(err, errVaultPending):
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Upload capacity temporarily unavailable", http.StatusTooManyRequests)
	case telegramTransient(err):
		davLog(r, err, http.StatusServiceUnavailable)
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Telegram is temporarily unavailable", http.StatusServiceUnavailable)
	default:
		davLog(r, err, http.StatusInternalServerError)
		http.Error(w, "WebDAV operation failed", http.StatusInternalServerError)
	}
}

// davLog records a failed WebDAV request by method, status and error class
// only: never its path, file name or credentials.
func davLog(r *http.Request, err error, status int) {
	attrs := append([]any{"method", r.Method, "status", status}, errorAttrs(err)...)
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "WebDAV operation failed", attrs...)
	} else {
		slog.WarnContext(r.Context(), "WebDAV operation failed", attrs...)
	}
}
