package api

import (
	"encoding/xml"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func withS3Keepalive(t *testing.T, interval time.Duration) {
	t.Helper()
	previous := s3KeepaliveInterval
	s3KeepaliveInterval = interval
	t.Cleanup(func() { s3KeepaliveInterval = previous })
}

func TestS3KeepaliveRespond(t *testing.T) {
	slow := func(err error) func() error {
		return func() error {
			time.Sleep(30 * time.Millisecond)
			return err
		}
	}
	result := func() any {
		return struct {
			XMLName xml.Name `xml:"Result"`
			Value   string
		}{Value: "ok"}
	}
	t.Run("fast failure keeps its status", func(t *testing.T) {
		withS3Keepalive(t, time.Hour)
		w := httptest.NewRecorder()
		failure := errors.New("boom")
		if err := s3KeepaliveRespond(w, httptest.NewRequest("POST", "/s3/drive/k", nil), func() error { return failure }, result); err != failure {
			t.Fatalf("uncommitted failure returned %v", err)
		}
		if w.Body.Len() != 0 || w.Flushed {
			t.Fatalf("wrote %q before the first interval", w.Body)
		}
	})
	t.Run("slow success", func(t *testing.T) {
		withS3Keepalive(t, 2*time.Millisecond)
		w := httptest.NewRecorder()
		if err := s3KeepaliveRespond(w, httptest.NewRequest("POST", "/s3/drive/k", nil), slow(nil), result); err != nil {
			t.Fatal(err)
		}
		body := w.Body.String()
		rest, ok := strings.CutPrefix(body, xml.Header)
		if w.Code != 200 || !w.Flushed || !ok || !strings.HasPrefix(rest, " ") || !strings.Contains(rest, "<Result><Value>ok</Value></Result>") {
			t.Fatalf("%d flushed=%v %q", w.Code, w.Flushed, body)
		}
		var parsed struct{ Value string }
		if err := xml.Unmarshal(w.Body.Bytes(), &parsed); err != nil || parsed.Value != "ok" {
			t.Fatalf("keepalive body does not parse: %v", err)
		}
	})
	t.Run("failure after commit is error XML", func(t *testing.T) {
		withS3Keepalive(t, 2*time.Millisecond)
		w := httptest.NewRecorder()
		failure := fmt.Errorf("post: %w", tg.ErrOutcomeUnknown)
		if err := s3KeepaliveRespond(w, httptest.NewRequest("POST", "/s3/drive/k", nil), slow(failure), result); err != nil {
			t.Fatalf("committed failure returned %v", err)
		}
		var parsed struct {
			XMLName xml.Name
			Code    string
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &parsed); err != nil || w.Code != 200 || parsed.XMLName.Local != "Error" || parsed.Code != "ServiceUnavailable" {
			t.Fatalf("%d %q: %v", w.Code, w.Body, err)
		}
	})
}

// Completing a real multipart upload with a tiny interval goes through the
// committed path and still returns a parsable result.
func TestS3CompleteMultipartKeepalive(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		withS3Keepalive(t, time.Millisecond)
		f := newS3Fixture(t, database)
		t.Cleanup(func() { _ = f.stop() })
		const key = "/big"
		out := f.signed(t, "POST", key+"?uploads=", "", "", nil, 200)
		var initiated struct{ UploadId string }
		if err := xml.Unmarshal(out.Body.Bytes(), &initiated); err != nil {
			t.Fatal(err)
		}
		upload := "?uploadId=" + url.QueryEscape(initiated.UploadId)
		first := strings.Repeat("A", 5<<20)
		tag1 := f.signed(t, "PUT", key+upload+"&partNumber=1", first, first, nil, 200).Header().Get("ETag")
		tag2 := f.signed(t, "PUT", key+upload+"&partNumber=2", "tail", "tail", nil, 200).Header().Get("ETag")
		complete := fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part>"+
			"<Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", tag1, tag2)
		out = f.signed(t, "POST", key+upload, complete, complete, nil, 200)
		rest, ok := strings.CutPrefix(out.Body.String(), xml.Header)
		var result struct {
			XMLName xml.Name
			Key     string
			ETag    string
		}
		if !ok || !strings.HasPrefix(rest, " ") || xml.Unmarshal(out.Body.Bytes(), &result) != nil ||
			result.XMLName.Local != "CompleteMultipartUploadResult" || result.Key != "big" || !strings.HasSuffix(result.ETag, `-2"`) {
			t.Fatalf("complete response %q", out.Body.String())
		}
		if got := f.signed(t, "GET", key, "", "", map[string]string{"Range": "bytes=5242879-5242883"}, 206).Body.String(); got != "Atail" {
			t.Fatal(got)
		}
	})
}
