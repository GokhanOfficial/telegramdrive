package api

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/s3auth"
)

const (
	s3MultipartTTL = 24 * time.Hour
	s3MaxUploads   = 32
	s3MaxParts     = 256 // Across all uploads, including zero-byte parts.
	// One user can take only a part of the process-wide limits.
	s3MaxUserUploads = 8
	s3MaxUserParts   = 192
	s3MaxPartNo      = 10000
	s3MinPartBytes   = 5 << 20
	s3MaxPartBytes   = 5 << 30
)

var (
	s3NoUpload    = s3Fault{404, "NoSuchUpload", "Multipart upload does not exist or has expired"}
	s3InvalidPart = s3Fault{400, "InvalidPart", "Multipart part or ETag does not match"}
	s3PartOrder   = s3Fault{400, "InvalidPartOrder", "Multipart parts must be in ascending order"}
	s3SmallPart   = s3Fault{400, "EntityTooSmall", "All parts except the final part must be at least 5 MiB"}
)

type s3MultipartUpload struct {
	owner             int64
	key               string
	req               uploadRequest
	expires           time.Time
	parts             map[int]s3StagedPart
	completing        bool
	checksumAlgorithm string
	checksumType      string
	fullMD5           string
}

type s3Multipart struct {
	mu      sync.Mutex
	uploads map[string]*s3MultipartUpload
	parts   int
	closed  bool
}

// All stored parts are unlinked spool files. The map is authoritative only
// within one server lifetime. A busy completion holds its files until it
// leaves the Telegram pipeline, even during a sweep or shutdown.
func (m *s3Multipart) start() func() {
	m.uploads = make(map[string]*s3MultipartUpload)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case now := <-ticker.C:
				m.reap(now)
			case <-stop:
				return
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(stop)
		<-done
		m.mu.Lock()
		defer m.mu.Unlock()
		m.closed = true
		for id, u := range m.uploads {
			if !u.completing {
				m.drop(id, u)
			}
		}
	})
}

func (m *s3Multipart) drop(id string, u *s3MultipartUpload) {
	delete(m.uploads, id)
	m.parts -= len(u.parts)
	for _, part := range u.parts {
		part.release()
	}
}

func (m *s3Multipart) reap(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reapLocked(now)
}

func (m *s3Multipart) reapLocked(now time.Time) {
	for id, u := range m.uploads {
		if !u.completing && !now.Before(u.expires) {
			m.drop(id, u)
		}
	}
}

func (m *s3Multipart) get(id string, owner int64, key string) (*s3MultipartUpload, error) {
	u := m.uploads[id]
	if u == nil || u.owner != owner || u.key != key || m.closed {
		return nil, s3NoUpload
	}
	if u.completing {
		return nil, s3Busy
	}
	if !time.Now().Before(u.expires) {
		m.drop(id, u)
		return nil, s3NoUpload
	}
	return u, nil
}

// usage counts the open uploads of owner and the parts they retain. The caller
// holds m.mu.
func (m *s3Multipart) usage(owner int64) (uploads, parts int) {
	for _, u := range m.uploads {
		if u.owner == owner {
			uploads++
			parts += len(u.parts)
		}
	}
	return uploads, parts
}

// roomForPart reports whether owner may add another part.
func (m *s3Multipart) roomForPart(owner int64) bool {
	_, parts := m.usage(owner)
	return m.parts < s3MaxParts && parts < s3MaxUserParts
}

func (m *s3Multipart) initiate(u *s3MultipartUpload) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reapLocked(time.Now())
	if uploads, _ := m.usage(u.owner); m.closed || len(m.uploads) >= s3MaxUploads || uploads >= s3MaxUserUploads {
		return "", s3Busy
	}
	id := hex.EncodeToString(randBytes(32))
	m.uploads[id] = u
	return id, nil
}

func (d protocolDrive) s3MultipartOperation(w http.ResponseWriter, r *http.Request, body *s3auth.Body, path s3Path, q url.Values, progress func()) error {
	if path.marker {
		return s3Invalid
	}
	if r.Method != http.MethodGet {
		if err := s3WriteConditions(r); err != nil {
			return err
		}
	}
	if len(q) == 1 && q.Has("uploads") && q.Get("uploads") == "" && r.Method == http.MethodPost {
		if err := s3VerifiedEmpty(r, body); err != nil {
			return err
		}
		return d.s3Initiate(w, r, path)
	}
	id := q.Get("uploadId")
	if len(id) != 64 {
		return s3NoUpload
	}
	if _, err := hex.DecodeString(id); err != nil {
		return s3NoUpload
	}
	q.Del("uploadId")
	switch r.Method {
	case http.MethodPut:
		if r.Header.Get("If-None-Match") != "" {
			return s3Condition
		}
		if len(q) == 1 && q.Has("partNumber") && len(r.Header.Values("X-Amz-Copy-Source")) == 0 {
			no, err := strconv.Atoi(q.Get("partNumber"))
			if err != nil || no < 1 || no > s3MaxPartNo {
				return s3Invalid
			}
			return d.s3UploadPart(w, r, body, path, id, no, progress)
		}
	case http.MethodGet:
		for key := range q {
			if key != "max-parts" && key != "part-number-marker" {
				return s3Unsupported
			}
		}
		if err := s3VerifiedEmpty(r, body); err != nil {
			return err
		}
		return d.s3ListParts(w, q, id, path)
	case http.MethodPost:
		if len(q) == 0 {
			return d.s3Complete(w, r, body, id, path, progress)
		}
	case http.MethodDelete:
		if len(q) == 0 {
			if err := s3VerifiedEmpty(r, body); err != nil {
				return err
			}
			m := &d.s.multipart
			m.mu.Lock()
			defer m.mu.Unlock()
			u, err := m.get(id, d.owner, path.key)
			if err != nil {
				return err
			}
			m.drop(id, u)
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
	}
	return s3Unsupported
}

func (d protocolDrive) s3Initiate(w http.ResponseWriter, r *http.Request, path s3Path) error {
	if !d.s.spool.config.Enabled {
		return errSpoolDisabled
	}
	req, err := s3UploadRequest(r, path)
	if err != nil {
		return err
	}
	algorithm, err := s3RequestedChecksum(r.Header)
	if err != nil {
		return err
	}
	checksumType := r.Header.Get("X-Amz-Checksum-Type")
	fullMD5 := r.Header.Get("X-Amz-Meta-Md5chksum")
	if checksumType != "" && checksumType != "FULL_OBJECT" && checksumType != "COMPOSITE" {
		return s3Invalid
	}
	if fullMD5 != "" {
		digest, err := base64.StdEncoding.Strict().DecodeString(fullMD5)
		if err != nil || len(digest) != md5.Size {
			return s3Invalid
		}
	}
	id, err := d.s.multipart.initiate(&s3MultipartUpload{
		owner: d.owner, key: path.key, req: req, expires: time.Now().Add(s3MultipartTTL),
		parts: make(map[int]s3StagedPart), checksumAlgorithm: algorithm, checksumType: checksumType, fullMD5: fullMD5,
	})
	if err != nil {
		return err
	}
	s3XML(w, http.StatusOK, struct {
		XMLName               xml.Name `xml:"InitiateMultipartUploadResult"`
		XMLNS                 string   `xml:"xmlns,attr"`
		Bucket, Key, UploadId string
	}{XMLNS: s3Namespace, Bucket: s3Bucket, Key: path.key, UploadId: id})
	return nil
}

func (d protocolDrive) s3UploadPart(w http.ResponseWriter, r *http.Request, body *s3auth.Body, path s3Path, id string, no int, progress func()) error {
	m := &d.s.multipart
	m.mu.Lock()
	u, err := m.get(id, d.owner, path.key)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	algorithm := u.checksumAlgorithm
	if _, exists := u.parts[no]; !exists && !m.roomForPart(d.owner) {
		m.mu.Unlock()
		return s3Busy
	}
	m.mu.Unlock()
	part, err := d.s.s3Stage(r, d.owner, body, s3MaxPartBytes, algorithm, progress)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err = m.get(id, d.owner, path.key)
	if err != nil {
		part.release()
		return err
	}
	if previous, exists := u.parts[no]; exists {
		previous.release()
	} else {
		if !m.roomForPart(d.owner) {
			part.release()
			return s3Busy
		}
		m.parts++
	}
	u.parts[no] = part
	for name, checksum := range part.checksums {
		w.Header().Set(name, checksum)
	}
	w.Header().Set("ETag", part.etag())
	w.WriteHeader(http.StatusOK)
	return nil
}

func (p s3StagedPart) etag() string { return s3QuoteETag(hex.EncodeToString(p.md5[:])) }

type s3XMLChecksums struct {
	ChecksumCRC32     string `xml:",omitempty"`
	ChecksumCRC32C    string `xml:",omitempty"`
	ChecksumCRC64NVME string `xml:",omitempty"`
	ChecksumSHA1      string `xml:",omitempty"`
	ChecksumSHA256    string `xml:",omitempty"`
}

func (p s3StagedPart) xmlChecksums() s3XMLChecksums {
	return s3XMLChecksums{
		ChecksumCRC32:     p.checksums[s3ChecksumHeader("CRC32")],
		ChecksumCRC32C:    p.checksums[s3ChecksumHeader("CRC32C")],
		ChecksumCRC64NVME: p.checksums[s3ChecksumHeader("CRC64NVME")],
		ChecksumSHA1:      p.checksums[s3ChecksumHeader("SHA1")],
		ChecksumSHA256:    p.checksums[s3ChecksumHeader("SHA256")],
	}
}

func (d protocolDrive) s3ListParts(w http.ResponseWriter, q url.Values, id string, path s3Path) error {
	limit, err := s3PageSize(q, "max-parts", s3MaxPage)
	if err != nil {
		return err
	}
	marker := 0
	if q.Has("part-number-marker") {
		marker, err = strconv.Atoi(q.Get("part-number-marker"))
		if err != nil || marker < 0 || marker > s3MaxPartNo {
			return s3Invalid
		}
	}
	type partInfo struct {
		PartNumber         int
		LastModified, ETag string
		Size               int64
		s3XMLChecksums
	}
	result := struct {
		XMLName                                       xml.Name `xml:"ListPartsResult"`
		XMLNS                                         string   `xml:"xmlns,attr"`
		Bucket, Key, UploadId                         string
		PartNumberMarker, MaxParts                    int
		NextPartNumberMarker                          int `xml:",omitempty"`
		IsTruncated                                   bool
		StorageClass, ChecksumAlgorithm, ChecksumType string
		Parts                                         []partInfo `xml:"Part"`
	}{XMLNS: s3Namespace, Bucket: s3Bucket, Key: path.key, UploadId: id,
		PartNumberMarker: marker, MaxParts: limit, StorageClass: "STANDARD"}

	m := &d.s.multipart
	m.mu.Lock()
	u, err := m.get(id, d.owner, path.key)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	result.ChecksumAlgorithm, result.ChecksumType = u.checksumAlgorithm, u.checksumType
	numbers := make([]int, 0, len(u.parts))
	for no := range u.parts {
		if no > marker {
			numbers = append(numbers, no)
		}
	}
	slices.Sort(numbers)
	if limit > 0 {
		for _, no := range numbers[:min(len(numbers), limit)] {
			part := u.parts[no]
			result.Parts = append(result.Parts, partInfo{no, part.date, part.etag(), part.size, part.xmlChecksums()})
		}
		if len(numbers) > limit {
			result.IsTruncated = true
			result.NextPartNumberMarker = numbers[limit-1]
		}
	}
	m.mu.Unlock()
	s3XML(w, http.StatusOK, result)
	return nil
}

type s3CompletedPart struct {
	PartNumber int
	ETag       string
	s3XMLChecksums
}

func (m *s3Multipart) beginComplete(id string, owner int64, key string, requested []s3CompletedPart) (*s3MultipartUpload, []s3StagedPart, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.get(id, owner, key)
	if err != nil {
		return nil, nil, 0, err
	}
	parts := make([]s3StagedPart, 0, len(requested))
	var total int64
	var last int
	for i, p := range requested {
		if p.PartNumber <= last {
			return nil, nil, 0, s3PartOrder
		}
		last = p.PartNumber
		part, ok := u.parts[p.PartNumber]
		if !ok || p.ETag != part.etag() && s3QuoteETag(p.ETag) != part.etag() {
			return nil, nil, 0, s3InvalidPart
		}
		if i < len(requested)-1 && part.size < s3MinPartBytes {
			return nil, nil, 0, s3SmallPart
		}
		if part.size > maxUploadSize-total {
			return nil, nil, 0, s3TooLarge
		}
		if !p.s3XMLChecksums.match(part.xmlChecksums()) {
			return nil, nil, 0, s3InvalidPart
		}
		total += part.size
		parts = append(parts, part)
	}
	u.completing = true
	return u, parts, total, nil
}

func (c s3XMLChecksums) match(actual s3XMLChecksums) bool {
	return (c.ChecksumCRC32 == "" || c.ChecksumCRC32 == actual.ChecksumCRC32) &&
		(c.ChecksumCRC32C == "" || c.ChecksumCRC32C == actual.ChecksumCRC32C) &&
		(c.ChecksumCRC64NVME == "" || c.ChecksumCRC64NVME == actual.ChecksumCRC64NVME) &&
		(c.ChecksumSHA1 == "" || c.ChecksumSHA1 == actual.ChecksumSHA1) &&
		(c.ChecksumSHA256 == "" || c.ChecksumSHA256 == actual.ChecksumSHA256)
}

func (d protocolDrive) s3Complete(w http.ResponseWriter, r *http.Request, body *s3auth.Body, id string, path s3Path, progress func()) error {
	// Complete's x-amz-checksum-* headers describe the assembled object.
	// Content-MD5 and SigV4 still validate the control XML itself.
	controlHeaders := r.Header.Clone()
	for name := range controlHeaders {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-checksum-") {
			controlHeaders.Del(name)
		}
	}
	payload, err := s3ReadControl(body, controlHeaders)
	if err != nil {
		return err
	}
	var request struct {
		XMLName xml.Name          `xml:"CompleteMultipartUpload"`
		Parts   []s3CompletedPart `xml:"Part"`
	}
	if err := s3DecodeXML(payload, &request); err != nil || len(request.Parts) == 0 || len(request.Parts) > s3MaxParts {
		return s3Invalid
	}
	m := &d.s.multipart
	u, parts, total, err := m.beginComplete(id, d.owner, path.key, request.Parts)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if published || m.closed || !time.Now().Before(u.expires) {
			m.drop(id, u)
		} else {
			u.completing = false
		}
	}()
	if size := r.Header.Get("X-Amz-Mp-Object-Size"); size != "" {
		bytes, err := strconv.ParseInt(size, 10, 64)
		if err != nil || bytes != total {
			return s3Invalid
		}
	}
	if err := s3CompleteChecksums(r.Context(), r.Header, u, parts); err != nil {
		return err
	}
	md := md5.New()
	for _, part := range parts {
		_, _ = md.Write(part.md5[:])
	}
	req := u.req
	req.size, req.staged = total, s3StagedParts(parts)
	req.s3ETag = hex.EncodeToString(md.Sum(nil)) + "-" + strconv.Itoa(len(parts))
	return s3KeepaliveRespond(w, r, func() error {
		_, err := d.put(r.Context(), req, nil, progress)
		published = err == nil
		return err
	}, func() any {
		return struct {
			XMLName                     xml.Name `xml:"CompleteMultipartUploadResult"`
			XMLNS                       string   `xml:"xmlns,attr"`
			Location, Bucket, Key, ETag string
		}{XMLNS: s3Namespace, Location: s3Root + "/" + s3Bucket + "/" + s3URLEncodedPath(path.key),
			Bucket: s3Bucket, Key: path.key, ETag: s3QuoteETag(req.s3ETag)}
	})
}

// s3KeepaliveRespond runs a long operation under a keepalive and writes
// result() on success. Once the 200 status is sent, a failure is reported as
// S3 error XML in the body, as S3 does for a CompleteMultipartUpload that
// fails after it started. It returns run's error only while the response is
// still uncommitted, for the caller's normal error path.
func s3KeepaliveRespond(w http.ResponseWriter, r *http.Request, run func() error, result func() any) error {
	keepalive := startS3Keepalive(w, s3KeepaliveInterval)
	defer keepalive.stop()
	err := run()
	committed := keepalive.stop()
	if err != nil && !committed {
		return err
	}
	var body any
	if err != nil {
		fault, _ := s3FaultFor(r, err)
		body = s3ErrorBody(fault)
	} else {
		body = result()
	}
	if committed {
		_ = xml.NewEncoder(w).Encode(body)
	} else {
		s3XML(w, http.StatusOK, body)
	}
	return nil
}

// s3KeepaliveInterval is how long CompleteMultipartUpload stays silent before
// committing its response and between whitespace keepalives. Clients such as
// rclone and the AWS SDKs abort requests idle for about five minutes, while
// posting a multi-GB object can take longer.
var s3KeepaliveInterval = 15 * time.Second

// s3Keepalive sends, after an interval of silence, a 200 status with the XML
// prolog and then a space every interval until stopped, as S3 does during a
// long CompleteMultipartUpload. A request that finishes within the first
// interval keeps its normal status code.
type s3Keepalive struct {
	done, exited chan struct{}
	stopOnce     sync.Once
	committed    bool // written by the goroutine; read after exited
}

func startS3Keepalive(w http.ResponseWriter, interval time.Duration) *s3Keepalive {
	k := &s3Keepalive{done: make(chan struct{}), exited: make(chan struct{})}
	go func() {
		defer close(k.exited)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		flush := http.NewResponseController(w)
		for {
			select {
			case <-k.done:
				return
			case <-ticker.C:
			}
			if !k.committed {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, xml.Header)
				k.committed = true
			} else {
				_, _ = io.WriteString(w, " ")
			}
			_ = flush.Flush()
		}
	}()
	return k
}

// stop ends the keepalive and reports whether the response was committed.
func (k *s3Keepalive) stop() bool {
	k.stopOnce.Do(func() {
		close(k.done)
	})
	<-k.exited
	return k.committed
}

// s3StagedParts is the object that the staged parts of an upload form.
type s3StagedParts []s3StagedPart

func (parts s3StagedParts) section(off, n int64) io.Reader {
	var streams []io.Reader
	for _, part := range parts {
		if off < part.size && n > 0 {
			take := min(n, part.size-off)
			streams = append(streams, part.section(off, take))
			n -= take
			off = part.size
		}
		off -= part.size
	}
	return io.MultiReader(streams...)
}

func s3CompleteChecksums(ctx context.Context, headers http.Header, u *s3MultipartUpload, parts []s3StagedPart) error {
	checksumType := headers.Get("X-Amz-Checksum-Type")
	if checksumType == "" {
		checksumType = u.checksumType
	} else if u.checksumType != "" && checksumType != u.checksumType {
		return s3Invalid
	}
	if checksumType != "" && checksumType != "FULL_OBJECT" && checksumType != "COMPOSITE" {
		return s3Invalid
	}

	var full []s3Checksum
	if u.fullMD5 != "" {
		md, _ := base64.StdEncoding.DecodeString(u.fullMD5)
		full = append(full, s3Checksum{hash: md5.New(), want: md})
	}
	for key, values := range headers {
		suffix, ok := strings.CutPrefix(strings.ToLower(key), "x-amz-checksum-")
		if !ok || s3ChecksumOption(suffix) {
			continue
		}
		algorithm := strings.ToUpper(suffix)
		digest := s3NewChecksum(algorithm)
		if digest == nil || algorithm == "MD5" || len(values) != 1 {
			return s3Invalid
		}
		raw, count, composite := strings.Cut(values[0], "-")
		isComposite := checksumType == "COMPOSITE" || checksumType == "" && composite
		if composite && (!isComposite || count != strconv.Itoa(len(parts))) {
			return s3Invalid
		}
		want, err := base64.StdEncoding.Strict().DecodeString(raw)
		if err != nil || len(want) != digest.Size() {
			return s3Invalid
		}
		checksum := s3Checksum{hash: digest, want: want}
		if !isComposite {
			full = append(full, checksum)
			continue
		}
		for _, part := range parts {
			sum, err := base64.StdEncoding.Strict().DecodeString(part.checksums[s3ChecksumHeader(algorithm)])
			if err != nil || len(sum) != digest.Size() {
				return s3InvalidPart
			}
			_, _ = digest.Write(sum)
		}
		if err := s3VerifyChecksums([]s3Checksum{checksum}); err != nil {
			return err
		}
	}
	if len(full) != 0 {
		buf := make([]byte, spoolBuffer)
		reader := s3StagedParts(parts).section(0, maxUploadSize)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := reader.Read(buf)
			for _, sum := range full {
				_, _ = sum.hash.Write(buf[:n])
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
		}
	}
	return s3VerifyChecksums(full)
}
