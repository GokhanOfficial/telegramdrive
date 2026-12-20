package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// captureLogs routes the default logger into a buffer for one test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func TestProtocolErrorStatusMapping(t *testing.T) {
	const secret = "/private/holiday photos/passport.jpg"
	timeout := bodyReadError(fmt.Errorf("read %s: %w", secret, os.ErrDeadlineExceeded))
	outcome := fmt.Errorf("send %s: %w", secret, tg.ErrOutcomeUnknown)
	network := fmt.Errorf("upload %s: %w", secret, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")})
	server := fmt.Errorf("upload %s: %w", secret, &tgerr.Error{Code: 500, Type: "INTERNAL"})
	truncated := bodyReadError(io.ErrUnexpectedEOF)
	// A network timeout from Telegram is transport trouble, not a slow client.
	telegramTimeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	for _, tc := range []struct {
		name               string
		err                error
		dav, s3, chunk     int
		retry, s3Code      string
		category, s3Logged string
	}{
		{"client read timeout", timeout, 408, 408, 408, "", "RequestTimeout", "client_read_timeout", "yes"},
		{"outcome unknown", outcome, 503, 503, 503, "2", "ServiceUnavailable", "telegram_outcome_unknown", "yes"},
		{"network failure", network, 503, 503, 503, "2", "ServiceUnavailable", "telegram_transport", "yes"},
		{"telegram 500", server, 503, 503, 503, "2", "ServiceUnavailable", "telegram_transport", "yes"},
		{"telegram timeout", telegramTimeout, 503, 503, 503, "2", "ServiceUnavailable", "telegram_transport", "yes"},
		{"truncated body", truncated, 400, 400, 400, "", "InvalidRequest", "client_body", "no"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			if got := errorCategory(tc.err); got != tc.category {
				t.Fatalf("category %q, want %q", got, tc.category)
			}
			r := httptest.NewRequest("PUT", "/dav/x", nil)
			w := httptest.NewRecorder()
			davError(w, r, tc.err)
			if w.Code != tc.dav || w.Header().Get("Retry-After") != tc.retry {
				t.Fatalf("WebDAV: %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
			}
			w = httptest.NewRecorder()
			s3Error(w, httptest.NewRequest("PUT", "/s3/drive/x", nil), tc.err)
			if w.Code != tc.s3 || w.Header().Get("Retry-After") != tc.retry || !strings.Contains(w.Body.String(), "<Code>"+tc.s3Code+"</Code>") {
				t.Fatalf("S3: %d Retry-After %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
			}
			w = httptest.NewRecorder()
			chunkError(w, r, tc.err)
			if w.Code != tc.chunk {
				t.Fatalf("upload chunk: %d %s", w.Code, w.Body)
			}
			out := logs.String()
			if strings.Contains(out, "passport") || strings.Contains(out, "holiday") {
				t.Fatalf("log leaked request data: %s", out)
			}
			if logged := strings.Contains(out, "S3 operation failed"); logged != (tc.s3Logged == "yes") ||
				logged && !strings.Contains(out, "category="+tc.category) {
				t.Fatalf("S3 log: %s", out)
			}
		})
	}
}

type deadlineAfter struct {
	r io.Reader
}

func (d *deadlineAfter) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err == io.EOF {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

// A streaming S3 PUT whose body stalls past the read deadline returns 408,
// which rclone retries, instead of a generic 400.
func TestS3StalledPutBodyIsRequestTimeout(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3FixtureSpool(t, database, false)
		t.Cleanup(func() { _ = f.stop() })
		payload := strings.Repeat("x", 1<<20)
		r := httptest.NewRequest("PUT", "/s3/drive/stalled", &deadlineAfter{strings.NewReader(payload[:300<<10])})
		r.ContentLength = int64(len(payload))
		f.key.sign(r, payload)
		out := s3Expect(t, f.handler, r, http.StatusRequestTimeout)
		if !strings.Contains(out.Body.String(), "<Code>RequestTimeout</Code>") {
			t.Fatal(out.Body.String())
		}
		f.signed(t, "HEAD", "/stalled", "", "", nil, 404)
	})
}
