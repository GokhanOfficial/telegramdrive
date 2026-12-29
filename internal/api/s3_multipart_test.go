package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestS3Multipart(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3Fixture(t, database)
		t.Cleanup(func() { _ = f.stop() })
		const key = "/replace"
		signed := f.signed
		signed(t, "PUT", key, "before", "before", nil, 200)
		start := func() string {
			t.Helper()
			out := signed(t, "POST", key+"?uploads=", "", "", nil, 200)
			var response struct{ UploadId string }
			if err := xml.Unmarshal(out.Body.Bytes(), &response); err != nil || response.UploadId == "" {
				t.Fatal("invalid initiation response", out.Body.String(), err)
			}
			return "?uploadId=" + url.QueryEscape(response.UploadId)
		}
		upload := start()
		first := strings.Repeat("A", 5<<20)
		put := func(part, actual, digest string, status int) string {
			return signed(t, "PUT", key+upload+"&partNumber="+part, actual, digest, nil, status).Header().Get("ETag")
		}
		firstTag := put("1", first, first, 200)
		staleTag := put("2", "old", "old", 200)
		lastTag := put("2", "final", "final", 200)
		put("2", "bad", "old", 400)
		signed(t, "PUT", "/foreign"+upload+"&partNumber=3", "bad", "bad", nil, 404)
		out := signed(t, "GET", key+upload+"&max-parts=1", "", "", nil, 200)
		var parts struct {
			Truncated bool `xml:"IsTruncated"`
			Next      int  `xml:"NextPartNumberMarker"`
			Parts     []struct {
				PartNumber int
				ETag       string
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(out.Body.Bytes(), &parts); err != nil || !parts.Truncated || parts.Next != 1 || len(parts.Parts) != 1 || parts.Parts[0].ETag != firstTag {
			t.Fatal(out.Body.String(), err)
		}
		out = signed(t, "GET", key+upload+"&part-number-marker=1", "", "", nil, 200)
		parts.Parts = nil
		if err := xml.Unmarshal(out.Body.Bytes(), &parts); err != nil || parts.Truncated || len(parts.Parts) != 1 || parts.Parts[0].ETag != lastTag {
			t.Fatal(out.Body.String(), err)
		}
		complete := func(last string) string {
			return fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", firstTag, last)
		}
		wrong, valid := complete(staleTag), complete(lastTag)
		signed(t, "POST", key+upload, wrong, wrong, nil, 400)
		signed(t, "POST", key+upload, valid, wrong, nil, 400)
		signed(t, "DELETE", key+upload, "", "tampered", nil, 400)
		if got := signed(t, "GET", key, "", "", nil, 200).Body.String(); got != "before" {
			t.Fatal(got)
		}
		signed(t, "POST", key+upload, valid, valid, map[string]string{"X-Amz-Mp-Object-Size": "1"}, 400)
		checksum := sha256.Sum256([]byte("before"))
		checks := map[string]string{
			"X-Amz-Checksum-Type":   "FULL_OBJECT",
			"X-Amz-Checksum-Sha256": base64.StdEncoding.EncodeToString(checksum[:]),
		}
		signed(t, "POST", key+upload, valid, valid, checks, 400)
		if got := signed(t, "GET", key, "", "", nil, 200).Body.String(); got != "before" {
			t.Fatal(got)
		}
		checksum = sha256.Sum256([]byte(first + "final"))
		checks["X-Amz-Checksum-Sha256"] = base64.StdEncoding.EncodeToString(checksum[:])
		signed(t, "POST", key+upload, valid, valid, checks, 200)
		out = signed(t, "GET", key, "", "", map[string]string{"Range": "bytes=5242878-5242884"}, 206)
		if out.Body.String() != "AAfinal" {
			t.Fatal(out.Body.String())
		}
		signed(t, "GET", key+upload, "", "", nil, 404)

		upload = start()
		put("1", "discard", "discard", 200)
		signed(t, "DELETE", key+upload, "", "", nil, 204)
		signed(t, "GET", key+upload, "", "", nil, 404)
		upload = start()
		put("1", "restart", "restart", 200)
		if err := f.stop(); err != nil {
			t.Fatal(err)
		}
		handler, closeAPI := New(database, f.cfg, nil)
		t.Cleanup(func() { _ = closeAPI() })
		f.handler = handler
		f.signed(t, "GET", key+upload, "", "", nil, 404)
		out = f.signed(t, "GET", key, "", "", map[string]string{"Range": "bytes=5242880-"}, 206)
		if out.Body.String() != "final" {
			t.Fatal(out.Body.String())
		}
	})
}

func TestS3MultipartExpiryAndCapacity(t *testing.T) {
	m := &s3Multipart{}
	stop := m.start()
	defer stop()
	dir := t.TempDir()
	spool := &uploadSpool{config: config.SpoolConfig{Enabled: true, Dir: dir, MaxBytes: 8}}
	var firstID string
	for i := range s3MaxUploads {
		u := &s3MultipartUpload{owner: int64(1 + i/s3MaxUserUploads), key: "same-name", expires: time.Now().Add(time.Hour), parts: make(map[int]s3StagedPart)}
		id, err := m.initiate(u)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstID = id
			file, err := spool.stage(t.Context(), strings.NewReader("retained"), 8, false, func() {})
			if err != nil {
				t.Fatal(err)
			}
			m.mu.Lock()
			u.parts[1] = s3StagedPart{stagedUpload: file}
			m.parts++
			_, err = m.get(firstID, 2, u.key)
			m.mu.Unlock()
			if err != s3NoUpload {
				t.Fatalf("multipart ID was visible to another owner: %v", err)
			}
		}
	}
	if _, err := m.initiate(&s3MultipartUpload{}); err != s3Busy {
		t.Fatalf("abandoned uploads exceeded cap: %v", err)
	}
	if _, err := spool.stage(t.Context(), strings.NewReader("x"), 8, false, func() {}); err != errSpoolFull {
		t.Fatalf("staged multipart bytes escaped spool limit: %v", err)
	}
	m.reap(time.Now().Add(2 * time.Hour))
	stop()
	if m.parts != 0 || len(m.uploads) != 0 || spool.bytes != 0 {
		t.Fatalf("expiry retained uploads=%d parts=%d bytes=%d", len(m.uploads), m.parts, spool.bytes)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("spool retained named files: %v, %v", files, err)
	}
}
