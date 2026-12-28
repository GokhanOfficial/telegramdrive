package api

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/s3auth"
)

var (
	s3NoKey     = s3Fault{404, "NoSuchKey", "Object does not exist"}
	s3Condition = s3Fault{412, "PreconditionFailed", "Object precondition failed or is unsupported"}
	s3Conflict  = s3Fault{409, "Conflict", "Object conflicts with an existing file or directory"}
)

const s3TimeFormat = "2006-01-02T15:04:05.000Z"

func s3Time(t time.Time) string { return t.UTC().Format(s3TimeFormat) }

func s3ETag(n node) string {
	if n.Kind == "dir" || n.Size == 0 && n.S3ETag == "" {
		return s3QuoteETag(s3EmptyETag)
	}
	if n.S3ETag != "" {
		return s3QuoteETag(n.S3ETag)
	}
	// Phase 1 objects have no MD5. A per-node, opaque validator still
	// supports conditional reads without making an MD5 claim to clients.
	return s3QuoteETag("tgd-" + n.UID)
}

const s3EmptyETag = "d41d8cd98f00b204e9800998ecf8427e"

func s3QuoteETag(etag string) string { return `"` + etag + `"` }

type s3Path struct {
	names  []string
	key    string
	marker bool
}

func parseS3Path(key string) (s3Path, error) {
	if key == "" {
		return s3Path{}, s3Invalid
	}
	marker := strings.HasSuffix(key, "/")
	var names []string
	for raw := range strings.SplitSeq(strings.TrimSuffix(key, "/"), "/") {
		name, err := url.PathUnescape(raw)
		if err != nil {
			return s3Path{}, s3Invalid
		}
		names = append(names, name)
	}
	if err := validateProtocolPath(names); err != nil {
		return s3Path{}, s3Invalid
	}
	decoded := strings.Join(names, "/")
	if marker {
		decoded += "/"
	}
	return s3Path{names, decoded, marker}, nil
}

func s3WriteConditions(r *http.Request) error {
	if r.Header.Get("If-Match") != "" || r.Header.Get("If-Unmodified-Since") != "" ||
		r.Header.Get("If-Modified-Since") != "" || (r.Header.Get("If-None-Match") != "" &&
		(r.Method != http.MethodPut || r.Header.Get("If-None-Match") != "*")) {
		return s3Condition
	}
	if r.Header.Get("Content-Range") != "" {
		return s3Invalid
	}
	for name := range r.Header {
		switch lower := strings.ToLower(name); {
		case strings.HasPrefix(lower, "x-amz-server-side-encryption"), strings.HasPrefix(lower, "x-amz-grant-"),
			strings.HasPrefix(lower, "x-amz-object-lock-"), lower == "x-amz-tagging":
			return s3Unsupported
		}
	}
	if acl := r.Header.Get("X-Amz-Acl"); acl != "" && acl != "private" {
		return s3Unsupported
	}
	if storageClass := r.Header.Get("X-Amz-Storage-Class"); storageClass != "" && storageClass != "STANDARD" {
		return s3Unsupported
	}
	return nil
}

func s3UploadRequest(r *http.Request, path s3Path) (uploadRequest, error) {
	mtime := time.Now().UTC().Truncate(time.Second)
	if raw := r.Header.Get("X-Amz-Meta-Mtime"); raw != "" {
		sec, fraction, _ := strings.Cut(raw, ".")
		seconds, err := strconv.ParseInt(sec, 10, 64)
		if err != nil || seconds < -62135596800 || seconds > 253402300799 || len(fraction) > 9 {
			return uploadRequest{}, s3Invalid
		}
		nanos := int64(0)
		if fraction != "" {
			for _, char := range fraction {
				if char < '0' || char > '9' {
					return uploadRequest{}, s3Invalid
				}
			}
			nanos, _ = strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
		}
		if strings.HasPrefix(sec, "-") {
			nanos = -nanos
		}
		mtime = time.Unix(seconds, nanos).UTC().Truncate(time.Microsecond)
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return uploadRequest{path: path.names, mtime: mtime, mime: contentType, createParents: true,
		overwrite: r.Header.Get("If-None-Match") != "*"}, nil
}

func (d protocolDrive) s3Put(w http.ResponseWriter, r *http.Request, body *s3auth.Body, path s3Path, progress func()) error {
	req, err := s3UploadRequest(r, path)
	if err != nil {
		return err
	}
	if path.marker || r.ContentLength == 0 {
		if err := s3VerifiedEmpty(r, body); err != nil {
			return err
		}
		req.s3ETag = s3EmptyETag
		if path.marker {
			err = d.s3Mkdir(r.Context(), req)
		} else {
			_, err = d.put(r.Context(), req, http.NoBody, func() {})
		}
		if err != nil {
			return err
		}
	} else if r.ContentLength > 0 {
		etag, checksums, err := d.s3StreamPut(r, body, req, progress)
		if err != nil {
			return err
		}
		req.s3ETag = etag
		for name, checksum := range checksums {
			w.Header().Set(name, checksum)
		}
	} else {
		// Unknown length: stage the body to learn its size.
		part, err := d.s.s3Stage(r, d.owner, body, maxUploadSize, "", progress)
		if err != nil {
			return err
		}
		defer part.release()
		req.size, req.s3ETag, req.staged = part.size, hex.EncodeToString(part.md5[:]), part
		if _, err := d.put(r.Context(), req, nil, progress); err != nil {
			return err
		}
		for name, checksum := range part.checksums {
			w.Header().Set(name, checksum)
		}
	}
	w.Header().Set("ETag", s3QuoteETag(req.s3ETag))
	w.WriteHeader(http.StatusOK)
	return nil
}

func (d protocolDrive) s3Mkdir(ctx context.Context, req uploadRequest) error {
	return d.change(ctx, func(tx *sql.Tx) error {
		parent, name, err := d.writeParent(ctx, tx, req.path, true)
		if err != nil {
			return err
		}
		_, _, err = d.s.makeDirectory(ctx, tx, d.owner, parent, name, req.overwrite)
		if !req.overwrite && errors.Is(err, errNameConflict) {
			return errPrecondition
		}
		return err
	})
}

func (d protocolDrive) s3Copy(w http.ResponseWriter, r *http.Request, path s3Path) error {
	raw := strings.TrimPrefix(r.Header.Get("X-Amz-Copy-Source"), "/")
	bucket, key, found := strings.Cut(raw, "/")
	if !found || bucket != s3Bucket {
		return s3NoBucket
	}
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-copy-source-") {
			return s3Unsupported
		}
	}
	if strings.Contains(key, "?") || path.marker {
		return s3Invalid
	}
	src, err := parseS3Path(key)
	if err != nil {
		return err
	}
	if src.marker {
		return s3NoKey
	}
	var n node
	if slices.Equal(src.names, path.names) {
		n, err = d.s3ReplaceMetadata(r, path)
	} else {
		_, n, err = d.copy(r.Context(), src.names, path.names, r.Header.Get("If-None-Match") != "*", false, true)
	}
	if err != nil {
		return err
	}
	s3XML(w, http.StatusOK, struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		XMLNS        string   `xml:"xmlns,attr"`
		LastModified string
		ETag         string
	}{XMLNS: s3Namespace, LastModified: s3Time(n.Modified), ETag: s3ETag(n)})
	return nil
}

// s3ReplaceMetadata serves a copy of an object onto itself, which is how S3
// clients such as rclone set the modification time of an object.
func (d protocolDrive) s3ReplaceMetadata(r *http.Request, path s3Path) (node, error) {
	if !strings.EqualFold(r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE") {
		return node{}, s3Invalid
	}
	req, err := s3UploadRequest(r, path)
	if err != nil {
		return node{}, err
	}
	var n node
	ctx := r.Context()
	err = d.change(ctx, func(tx *sql.Tx) error {
		current, err := d.lookup(ctx, tx, path.names)
		if err != nil {
			return err
		}
		if current.Kind != "file" {
			return sql.ErrNoRows
		}
		if !req.overwrite {
			return errPrecondition
		}
		if _, err := tx.ExecContext(ctx, d.s.db.Rebind(`UPDATE nodes SET modified_at = ?, mime = COALESCE(NULLIF(?, ''), mime),
			caption_rev = caption_rev + 1 WHERE id = ?`), req.mtime, req.mime, nodeID(current)); err != nil {
			return err
		}
		if _, err := d.s.jobs.EnqueueTx(ctx, tx, captionJob, nil, jobs.Dedupe(captionJob)); err != nil {
			return err
		}
		n, err = d.s.activeNode(ctx, tx, d.owner, nodeID(current))
		return err
	})
	return n, err
}

func (d protocolDrive) s3Content(w http.ResponseWriter, r *http.Request, path s3Path) error {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	n, err := d.lookup(ctx, d.s.db, path.names)
	if err != nil {
		return err
	}
	if (n.Kind == "dir") != path.marker {
		return s3NoKey
	}
	var reader io.ReadSeeker = strings.NewReader("")
	if n.Kind == "file" && r.Method == http.MethodGet {
		var download *downloadReader
		n, download, err = d.s.openDownload(ctx, d.owner, nodeID(n))
		if err != nil {
			return err
		}
		defer func() {
			cancel()
			_ = download.Close()
		}()
		if prefetchDownloadRange(r.Header.Get("Range"), n.Size) {
			if err := d.s.enablePrefetch(ctx, download); err != nil {
				return err
			}
		}
		reader = download
	} else if n.Kind == "file" {
		// ServeContent only seeks during HEAD, including ranged HEAD.
		reader = &downloadReader{size: n.Size}
	}
	if strings.Contains(r.Header.Get("Range"), ",") || len(r.Header.Values("Range")) > 1 {
		return s3Invalid
	}
	contentType := n.MIME
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": n.Name}))
	w.Header().Set("ETag", s3ETag(n))
	w.Header().Set("X-Amz-Meta-Mtime", formatS3Mtime(n.Modified))
	d.s.serveFileContent(w, r, d.owner, n, reader)
	return nil
}

func formatS3Mtime(t time.Time) string {
	seconds, nanos := t.Unix(), int64(t.Nanosecond())
	prefix := ""
	if seconds < 0 {
		prefix = "-"
		seconds = -seconds
		if nanos != 0 {
			seconds--
			nanos = 1e9 - nanos
		}
	}
	if nanos == 0 {
		return prefix + strconv.FormatInt(seconds, 10)
	}
	return prefix + strconv.FormatInt(seconds, 10) + "." + strings.TrimRight(strconv.FormatInt(1e9+nanos, 10)[1:], "0")
}

func (d protocolDrive) s3Delete(ctx context.Context, path s3Path) error {
	return d.change(ctx, func(tx *sql.Tx) error {
		n, err := d.lookup(ctx, tx, path.names)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if (n.Kind == "dir") != path.marker {
			return nil
		}
		if path.marker {
			var hasChildren bool
			err := tx.QueryRowContext(ctx, d.s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM nodes
				WHERE user_id = ? AND parent_id = ? AND trashed_at IS NULL)`), d.owner, nodeID(n)).Scan(&hasChildren)
			if err != nil {
				return err
			}
			if hasChildren {
				return s3Conflict
			}
		}
		return d.s.trashTree(ctx, tx, d.owner, nodeID(n), time.Now().UTC())
	})
}
