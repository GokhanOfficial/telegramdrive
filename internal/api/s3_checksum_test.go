package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

// x-amz-checksum-algorithm names an algorithm. It is not a checksum itself.
func TestS3ChecksumAlgorithm(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3Fixture(t, database)
		t.Cleanup(func() { _ = f.stop() })
		const name = "X-Amz-Checksum-Algorithm"
		digest := sha256.Sum256([]byte("content"))
		sum := base64.StdEncoding.EncodeToString(digest[:])
		out := f.signed(t, "PUT", "/single", "content", "content", map[string]string{name: "SHA256"}, 200)
		if got := out.Header().Get("X-Amz-Checksum-Sha256"); got != sum {
			t.Fatalf("PutObject returned checksum %q, want %q", got, sum)
		}
		f.signed(t, "PUT", "/empty", "", "", map[string]string{name: "SHA256"}, 200)
		f.signed(t, "PUT", "/single", "content", "content", map[string]string{name: "SHA256", "X-Amz-Checksum-Sha256": sum}, 200)
		f.signed(t, "PUT", "/single", "other", "other", map[string]string{name: "SHA256", "X-Amz-Checksum-Sha256": sum}, 400)
		for _, algorithm := range []string{"MD5", "unknown"} {
			f.signed(t, "PUT", "/single", "content", "content", map[string]string{name: algorithm}, 400)
			f.signed(t, "POST", "/multi?uploads=", "", "", map[string]string{name: algorithm}, 400)
		}

		out = f.signed(t, "POST", "/multi?uploads=", "", "", map[string]string{name: "CRC32"}, 200)
		var initiated struct{ UploadId string }
		if err := xml.Unmarshal(out.Body.Bytes(), &initiated); err != nil {
			t.Fatal(err)
		}
		upload := "/multi?uploadId=" + url.QueryEscape(initiated.UploadId)
		out = f.signed(t, "PUT", upload+"&partNumber=1", "content", "content", map[string]string{name: "CRC32"}, 200)
		crc := base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE([]byte("content"))))
		if got := out.Header().Get("X-Amz-Checksum-Crc32"); got != crc {
			t.Fatalf("UploadPart returned checksum %q, want %q", got, crc)
		}
		complete := "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + out.Header().Get("ETag") + "</ETag></Part></CompleteMultipartUpload>"
		f.signed(t, "POST", upload, complete, complete, map[string]string{name: "CRC32", "X-Amz-Checksum-Mode": "ENABLED",
			"X-Amz-Checksum-Type": "FULL_OBJECT", "X-Amz-Checksum-Crc32": crc}, 200)
		if got := f.signed(t, "GET", "/multi", "", "", nil, 200).Body.String(); got != "content" {
			t.Fatalf("stored %q", got)
		}
	})
}

// S3 clients set the modification time of an object by copying it onto itself.
func TestS3SelfCopyReplacesMetadata(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		id := uploadInto(t, s, 0, "a.bin", []byte("content"), func() {})
		correctnessSQL(t, s, "INSERT INTO nodes (uid,user_id,name,kind,created_at,modified_at) VALUES ('22222222222222222222222222222222',1,'dir','dir',?,?)",
			time.Now().UTC(), time.Now().UTC())
		serve := func(method, name string, headers map[string]string) *httptest.ResponseRecorder {
			t.Helper()
			r := httptest.NewRequest(method, "/", http.NoBody)
			for key, value := range headers {
				r.Header.Set(key, value)
			}
			path, err := parseS3Path(name)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			if method == "PUT" {
				r.Header.Set("X-Amz-Copy-Source", "/drive/"+name)
				err = d.s3Copy(w, r, path)
			} else {
				err = d.s3Content(w, r, path)
			}
			if err != nil {
				s3Error(w, r, err)
			}
			return w
		}
		before := serve("HEAD", "a.bin", nil)
		replace := map[string]string{"X-Amz-Metadata-Directive": "REPLACE", "X-Amz-Meta-Mtime": "1234567890.5", "Content-Type": "image/png"}

		for name, tc := range map[string]struct {
			key, code string
			headers   map[string]string
			status    int
		}{
			"no directive":   {"a.bin", "InvalidRequest", nil, 400},
			"COPY directive": {"a.bin", "InvalidRequest", map[string]string{"X-Amz-Metadata-Directive": "COPY"}, 400},
			"bad time":       {"a.bin", "InvalidRequest", map[string]string{"X-Amz-Metadata-Directive": "REPLACE", "X-Amz-Meta-Mtime": "x"}, 400},
			"missing":        {"b.bin", "NoSuchKey", replace, 404},
			"folder":         {"dir", "NoSuchKey", replace, 404},
			"must not exist": {"a.bin", "PreconditionFailed", map[string]string{"X-Amz-Metadata-Directive": "REPLACE", "If-None-Match": "*"}, 412},
		} {
			if w := serve("PUT", tc.key, tc.headers); w.Code != tc.status || !strings.Contains(w.Body.String(), "<Code>"+tc.code+"</Code>") {
				t.Errorf("%s: %d %s", name, w.Code, w.Body)
			}
		}
		if now := serve("HEAD", "a.bin", nil); now.Header().Get("X-Amz-Meta-Mtime") != before.Header().Get("X-Amz-Meta-Mtime") || pendingCaptionJobs(t, s) != 0 {
			t.Fatal("a refused copy changed the object")
		}

		if w := serve("PUT", "a.bin", replace); w.Code != 200 || !strings.Contains(w.Body.String(), "<LastModified>2009-02-13T23:31:30.500Z</LastModified>") ||
			!strings.Contains(w.Body.String(), "CopyObjectResult") {
			t.Fatalf("self-copy: %d %s", w.Code, w.Body)
		}
		h := serve("HEAD", "a.bin", nil).Header()
		if h.Get("X-Amz-Meta-Mtime") != "1234567890.5" || h.Get("Content-Type") != "image/png" || h.Get("ETag") != before.Header().Get("ETag") {
			t.Fatalf("after the self-copy: %v", h)
		}
		if data, err := readNode(t, s, id); err != nil || !bytes.Equal(data, []byte("content")) || storage.Stats().Calls["CopyDocument"] != 0 {
			t.Fatalf("content %q, %v", data, err)
		}
		// Without a time it is now, and without a type the old one stays.
		if pendingCaptionJobs(t, s) != 1 {
			t.Fatal("no caption sync was queued")
		}
		if err := s.syncCaptions(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if meta, err := caption.Parse(postedCaption(t, s, storage, id), nil); err != nil || meta.MTime != 1234567890 {
			t.Fatalf("posted caption %+v, %v", meta, err)
		}
		if w := serve("PUT", "a.bin", map[string]string{"X-Amz-Metadata-Directive": "replace"}); w.Code != 200 {
			t.Fatalf("self-copy without metadata: %d %s", w.Code, w.Body)
		}
		n, err := s.activeNode(t.Context(), s.db, 1, id)
		if err != nil || time.Since(n.Modified) > time.Minute || n.MIME != "image/png" {
			t.Fatalf("modified %v, type %q, %v", n.Modified, n.MIME, err)
		}
	})
}
