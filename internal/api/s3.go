package api

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/s3auth"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const (
	s3Root      = "/s3"
	s3Bucket    = "drive"
	s3Region    = "us-east-1"
	s3Namespace = "http://s3.amazonaws.com/doc/2006-03-01/"
)

type s3Fault struct {
	status        int
	code, message string
}

func (e s3Fault) Error() string { return e.message }

var (
	s3Denied      = s3Fault{403, "AccessDenied", "Invalid or revoked S3 credentials"}
	s3Invalid     = s3Fault{400, "InvalidRequest", "Invalid S3 request"}
	s3NoBucket    = s3Fault{404, "NoSuchBucket", "Bucket does not exist"}
	s3Unsupported = s3Fault{501, "NotImplemented", "S3 operation is not supported"}
	s3BadDigest   = s3Fault{400, "BadDigest", "Request checksum did not match"}
	s3TooLarge    = s3Fault{413, "EntityTooLarge", "Request exceeds the upload size limit"}
	s3Busy        = s3Fault{503, "SlowDown", "S3 capacity temporarily unavailable"}
)

func isS3Path(path string) bool { return path == s3Root || strings.HasPrefix(path, s3Root+"/") }

func s3XML(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(value)
}

func s3Error(w http.ResponseWriter, r *http.Request, err error) {
	fault, retry := s3FaultFor(r, err)
	if retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	w.Header().Set("X-Amz-Error-Code", fault.code)
	if r.Method == http.MethodHead {
		w.WriteHeader(fault.status)
		return
	}
	s3XML(w, fault.status, s3ErrorBody(fault))
}

func s3ErrorBody(fault s3Fault) any {
	return struct {
		XMLName xml.Name `xml:"Error"`
		Code    string
		Message string
	}{Code: fault.code, Message: fault.message}
}

// s3FaultFor maps err to an S3 error and a Retry-After value, and logs the
// failures an operator should see.
func s3FaultFor(r *http.Request, err error) (s3Fault, string) {
	var fault s3Fault
	var noAccount accounts.ErrNoAccount
	var flood tg.FloodWait
	retry := ""
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(r.Context()), context.DeadlineExceeded) {
		err = context.DeadlineExceeded // the operation timed out, the client is still there
	}
	switch {
	case errors.As(err, &fault):
	case errors.Is(err, sql.ErrNoRows):
		fault = s3NoKey
	case clientReadTimeout(err):
		fault = s3Fault{http.StatusRequestTimeout, "RequestTimeout", "The request body stopped arriving within the timeout"}
	case errors.Is(err, errStageSize), errors.Is(err, s3auth.ErrBodyTooLarge):
		fault = s3TooLarge
	case errors.Is(err, s3auth.ErrPayloadDigest):
		fault = s3BadDigest
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, s3auth.ErrBodyIncomplete),
		errors.Is(err, caption.ErrNameInvalid), errors.Is(err, caption.ErrPathInvalid), errors.Is(err, caption.ErrPathTooLong):
		fault = s3Invalid
	case errors.Is(err, errNameConflict), errors.Is(err, errCollection), errors.Is(err, errCycle), errors.Is(err, errMissingParent):
		fault = s3Conflict
	case errors.Is(err, errPrecondition):
		fault = s3Condition
	case errors.Is(err, errSpoolDisabled):
		fault = s3Fault{503, "ServiceUnavailable", "Enable the upload spool for this operation"}
	case errors.Is(err, errSpoolFull), errors.Is(err, errSpoolIO), errors.Is(err, errQuota):
		fault = s3Fault{507, "InsufficientStorage", "Upload storage capacity exhausted"}
	case errors.Is(err, errSpoolBusy), errors.Is(err, errUploadBusy), errors.Is(err, errCopyPending),
		errors.Is(err, errVaultPending), errors.Is(err, context.DeadlineExceeded), errors.As(err, &noAccount), errors.As(err, &flood):
		fault = s3Busy
	case errors.Is(err, errKeyLocked), errors.Is(err, errSetupRequired), errors.Is(err, errCopyUnavailable):
		fault = s3Fault{503, "ServiceUnavailable", "Object storage is unavailable"}
	case telegramTransient(err):
		fault, retry = s3Fault{503, "ServiceUnavailable", "Telegram is temporarily unavailable"}, "2"
	case errors.Is(err, errChunkBody):
		fault = s3Invalid
	default:
		fault = s3Fault{500, "InternalError", "Unable to complete S3 request"}
	}
	if fault != s3Busy && (fault.status == http.StatusRequestTimeout || fault.status >= http.StatusInternalServerError) {
		// Method, status and error class only: never keys, names or credentials.
		attrs := append([]any{"method", r.Method, "status", fault.status, "code", fault.code}, errorAttrs(err)...)
		if fault.status == http.StatusInternalServerError {
			slog.ErrorContext(r.Context(), "S3 operation failed", attrs...)
		} else {
			slog.WarnContext(r.Context(), "S3 operation failed", attrs...)
		}
	}
	return fault, retry
}

func (s *server) serveS3(w http.ResponseWriter, r *http.Request) {
	select {
	case s.s3Requests <- struct{}{}:
		defer func() { <-s.s3Requests }()
	default:
		s3Error(w, r, s3Busy)
		return
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	r = r.WithContext(ctx)
	limit := s3OperationTimeout
	operation := time.AfterFunc(limit, func() { cancel(context.DeadlineExceeded) })
	defer operation.Stop()
	progress := func() { operation.Reset(limit) }
	controller := http.NewResponseController(w)
	defer controller.SetReadDeadline(time.Time{})
	defer controller.SetWriteDeadline(time.Time{})
	pace := s3Pace{timeout: s3PaceTimeout, left: s3PaceTimeout, progress: progress}
	pace.setDeadline = controller.SetReadDeadline
	r.Body = &s3RequestBody{r.Body, pace}
	pace.setDeadline = controller.SetWriteDeadline
	w = &s3ResponseWriter{w, pace}
	var d protocolDrive
	verifier := s3auth.Verifier{
		Region: s3Region, MaxBodyBytes: maxUploadSize, AllowUnsignedPayload: true,
		Lookup: func(ctx context.Context, id string) (s3auth.Credential, bool) {
			credential, drive, ok := s.s3Credential(ctx, id)
			d = drive
			return credential, ok
		},
	}
	auth, err := verifier.Verify(r)
	if err != nil {
		if errors.Is(err, s3auth.ErrInvalidRequest) {
			err = s3Denied
		}
		s3Error(w, r, err)
		return
	}
	defer auth.Body.Close()
	if err := d.s3Operation(w, r, auth.Body, progress); err != nil {
		s3Error(w, r, err)
	}
}

func (d protocolDrive) s3Operation(w http.ResponseWriter, r *http.Request, body *s3auth.Body, progress func()) error {
	raw := strings.TrimPrefix(r.URL.EscapedPath(), s3Root)
	bucket, key, _ := strings.Cut(strings.TrimPrefix(raw, "/"), "/")
	q := r.URL.Query()
	for _, auth := range []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature", "x-id"} {
		q.Del(auth)
	}
	if bucket == "" {
		if key != "" || r.Method != http.MethodGet || len(q) != 0 {
			return s3Unsupported
		}
		if err := s3VerifiedEmpty(r, body); err != nil {
			return err
		}
		return d.s3ListBuckets(w, r)
	}
	if bucket != s3Bucket {
		return s3NoBucket
	}
	if key == "" {
		return d.s3BucketOperation(w, r, body, q)
	}
	path, err := parseS3Path(key)
	if err != nil {
		return err
	}
	if q.Has("uploads") || q.Has("uploadId") {
		return d.s3MultipartOperation(w, r, body, path, q, progress)
	}
	if len(q) != 0 {
		return s3Unsupported
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if err := s3VerifiedEmpty(r, body); err != nil {
			return err
		}
		return d.s3Content(w, r, path)
	}
	if err := s3WriteConditions(r); err != nil {
		return err
	}
	switch r.Method {
	case http.MethodPut:
		if len(r.Header.Values("X-Amz-Copy-Source")) == 0 {
			return d.s3Put(w, r, body, path, progress)
		}
		if err := s3VerifiedEmpty(r, body); err != nil {
			return err
		}
		return d.s3Copy(w, r, path)
	case http.MethodDelete:
		if err := s3VerifiedEmpty(r, body); err != nil {
			return err
		}
		if err := d.s3Delete(r.Context(), path); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return s3Unsupported
}

func (d protocolDrive) s3BucketOperation(w http.ResponseWriter, r *http.Request, body *s3auth.Body, q url.Values) error {
	w.Header().Set("X-Amz-Bucket-Region", s3Region)
	if r.Method == http.MethodPost && len(q) == 1 && q.Has("delete") {
		if err := s3WriteConditions(r); err != nil {
			return err
		}
		payload, err := s3ReadControl(body, r.Header)
		if err != nil {
			return err
		}
		return d.s3DeleteObjects(w, r, payload)
	}
	if err := s3VerifiedEmpty(r, body); err != nil {
		return err
	}
	switch r.Method {
	case http.MethodHead, http.MethodPut:
		if len(q) == 0 {
			w.WriteHeader(http.StatusOK)
			return nil
		}
	case http.MethodGet:
		if len(q) == 1 && q.Has("location") {
			s3XML(w, http.StatusOK, struct {
				XMLName xml.Name `xml:"LocationConstraint"`
				XMLNS   string   `xml:"xmlns,attr"`
			}{XMLNS: s3Namespace})
			return nil
		}
		for name := range q {
			switch name {
			case "list-type", "prefix", "delimiter", "max-keys", "encoding-type", "marker",
				"continuation-token", "start-after", "fetch-owner":
			default:
				return s3Unsupported
			}
		}
		return d.s3ListObjects(w, r, q)
	}
	return s3Unsupported
}

func s3EmptyBody(body *s3auth.Body) error {
	var extra [1]byte
	n, err := body.Read(extra[:])
	if n != 0 || err == nil {
		return s3Invalid
	}
	return body.Finish()
}
