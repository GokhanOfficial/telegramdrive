package api

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

func withS3Timeouts(t *testing.T, pace, operation time.Duration) {
	t.Helper()
	previousPace, previousOperation := s3PaceTimeout, s3OperationTimeout
	s3PaceTimeout, s3OperationTimeout = pace, operation
	t.Cleanup(func() { s3PaceTimeout, s3OperationTimeout = previousPace, previousOperation })
}

// s3Wire is the S3 endpoint behind a real connection with small socket
// buffers, so a slow peer is felt at once. Deadlines do nothing in a recorder.
type s3Wire struct {
	s       *server
	storage *pipelineStorage
	key     s3TestKey
	url     string
	client  *http.Client
	status  chan int // what the server answered, per PUT
}

func newS3Wire(t *testing.T) *s3Wire {
	t.Helper()
	database, err := db.Open(t.Context(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s, storage := pipelineServer(t, database)
	dir := t.TempDir()
	s.config.DataDir = dir
	s.spool.config = config.SpoolConfig{Enabled: true, Dir: dir, MaxBytes: 64 << 20}
	s.s3Requests = make(chan struct{}, 1)
	t.Cleanup(s.multipart.start())
	key := s3TestKey{ID: hex.EncodeToString(randBytes(16)), Secret: hex.EncodeToString(randBytes(32))}
	if err := database.InTx(t.Context(), func(tx *sql.Tx) error {
		return s.insertS3Credential(t.Context(), tx, 1, driveCredentialInfo{ID: key.ID, Label: "test", CreatedAt: time.Now().UTC()}, key.Secret)
	}); err != nil {
		t.Fatal(err)
	}
	shrink := func(conn net.Conn) {
		_ = conn.(*net.TCPConn).SetReadBuffer(64 << 10)
		_ = conn.(*net.TCPConn).SetWriteBuffer(64 << 10)
	}
	status := make(chan int, 64)
	web := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		meter := &downloadMeter{ResponseWriter: w}
		s.serveS3(meter, r)
		if r.Method == http.MethodPut {
			status <- meter.status
		}
	}))
	web.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		shrink(conn)
		return ctx
	}
	web.Start()
	t.Cleanup(web.Close)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, address)
		if err == nil {
			shrink(conn)
		}
		return conn, err
	}}}
	t.Cleanup(client.CloseIdleConnections)
	return &s3Wire{s: s, storage: storage, key: key, url: web.URL, client: client, status: status}
}

// send sends body and signs payload.
func (w *s3Wire) send(t *testing.T, method, path string, body io.Reader, length int64, payload string) (*http.Response, error) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, w.url+"/s3/drive"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.ContentLength = length
	w.key.sign(r, payload)
	return w.client.Do(r)
}

// do is send for a request that gets an answer. Close the returned body.
func (w *s3Wire) do(t *testing.T, method, path string, body io.Reader, length int64, payload string) *http.Response {
	t.Helper()
	resp, err := w.send(t, method, path, body, length, payload)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (w *s3Wire) expect(t *testing.T, method, path, payload string, want int) (http.Header, string) {
	t.Helper()
	resp := w.do(t, method, path, strings.NewReader(payload), int64(len(payload)), payload)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want {
		t.Fatalf("%s %s = %d, want %d: %.300s (%v)", method, path, resp.StatusCode, want, body, err)
	}
	return resp.Header, string(body)
}

// idle waits until the request gave its slot back.
func (w *s3Wire) idle(t *testing.T) {
	t.Helper()
	select {
	case w.s.s3Requests <- struct{}{}:
		<-w.s.s3Requests
	case <-time.After(10 * time.Second):
		t.Fatal("the request still holds its slot")
	}
}

// steadyReader pauses before every block of the given size.
type steadyReader struct {
	io.Reader
	block int64
	pause time.Duration
	left  int64
}

func (r *steadyReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		time.Sleep(r.pause)
		r.left = r.block
	}
	n, err := r.Reader.Read(p[:min(int64(len(p)), r.left)])
	r.left -= int64(n)
	return n, err
}

// Transfers that keep moving outlive every timeout, in both directions.
func TestS3SteadyTransfersAreNotCutOff(t *testing.T) {
	withS3Timeouts(t, 2500*time.Millisecond, 2500*time.Millisecond)
	w := newS3Wire(t)
	payload := string(pipelinePayload(8<<20, 7))
	steady := func(r io.Reader) io.Reader {
		return &steadyReader{Reader: r, block: 1 << 20, pause: 400 * time.Millisecond}
	}
	for _, tc := range []struct {
		name   string
		length int64
	}{{"known", int64(len(payload))}, {"unknown", -1}} {
		resp := w.do(t, "PUT", "/"+tc.name, steady(strings.NewReader(payload)), tc.length, payload)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("PUT of %s length = %d: %s", tc.name, resp.StatusCode, body)
		}
	}
	resp := w.do(t, "GET", "/known", nil, 0, "")
	defer resp.Body.Close()
	got, err := io.ReadAll(steady(resp.Body))
	if err != nil || string(got) != payload {
		t.Fatalf("GET ended after %d of %d bytes: %v", len(got), len(payload), err)
	}
}

// A client that stops or only trickles must give its request slot back.
func TestS3StalledTransfersAreCutOff(t *testing.T) {
	w := newS3Wire(t)
	payload := string(pipelinePayload(8<<20, 8))
	w.expect(t, "PUT", "/object", payload, 200)
	w.idle(t)
	withS3Timeouts(t, 300*time.Millisecond, time.Hour)
	t.Cleanup(func() { w.idle(t) })
	trickle := func(r io.Reader) io.Reader {
		return &steadyReader{Reader: r, block: 16 << 10, pause: 20 * time.Millisecond}
	}

	t.Run("stalled download", func(t *testing.T) {
		resp := w.do(t, "GET", "/object", nil, 0, "")
		defer resp.Body.Close()
		w.idle(t)
		if got, err := io.ReadAll(resp.Body); err == nil {
			t.Fatalf("read all %d bytes", len(got))
		}
	})
	t.Run("trickling download", func(t *testing.T) {
		resp := w.do(t, "GET", "/object", nil, 0, "")
		defer resp.Body.Close()
		if got, err := io.ReadAll(trickle(resp.Body)); err == nil {
			t.Fatalf("read all %d bytes", len(got))
		}
		w.idle(t)
	})
	for name, body := range map[string]func() io.Reader{
		"stalled upload": func() io.Reader {
			stalled, stop := io.Pipe()
			t.Cleanup(func() { stop.Close() })
			return io.MultiReader(strings.NewReader(payload[:2<<20]), stalled)
		},
		"trickling upload": func() io.Reader { return trickle(strings.NewReader(payload)) },
	} {
		for _, length := range []int64{int64(len(payload)), -1} {
			t.Run(fmt.Sprintf("%s of length %d", name, length), func(t *testing.T) {
				for len(w.status) > 0 {
					<-w.status
				}
				// The server hangs up after its answer. A client that is still
				// writing may notice that first, so ask the server.
				if resp, err := w.send(t, "PUT", "/slow", body(), length, payload); err == nil {
					resp.Body.Close()
				}
				select {
				case got := <-w.status:
					if got != http.StatusRequestTimeout {
						t.Fatalf("answered %d, want 408", got)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the upload was not cut off")
				}
				w.idle(t)
				w.expect(t, "HEAD", "/slow", "", 404)
			})
		}
	}
}

// Sending a completed upload to Telegram takes longer than the client pace
// and, in total, longer than an operation may stand still.
func TestS3CompleteOutlivesTimeouts(t *testing.T) {
	w := newS3Wire(t)
	_, body := w.expect(t, "POST", "/big?uploads=", "", 200)
	var initiated struct{ UploadId string }
	if err := xml.Unmarshal([]byte(body), &initiated); err != nil {
		t.Fatal(err)
	}
	upload := "/big?uploadId=" + initiated.UploadId
	part := string(pipelinePayload(8<<20, 9))
	parts := ""
	for no := 1; no <= 4; no++ {
		header, _ := w.expect(t, "PUT", fmt.Sprintf("%s&partNumber=%d", upload, no), part, 200)
		parts += fmt.Sprintf("<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", no, header.Get("ETag"))
	}
	w.idle(t)
	withS3Timeouts(t, 500*time.Millisecond, 1500*time.Millisecond)
	t.Cleanup(func() { w.idle(t) })
	w.storage.reset(func(context.Context, int) error {
		time.Sleep(150 * time.Millisecond)
		return nil
	}, nil)
	_, body = w.expect(t, "POST", upload, "<CompleteMultipartUpload>"+parts+"</CompleteMultipartUpload>", 200)
	if !strings.Contains(body, "<CompleteMultipartUploadResult") {
		t.Fatal(body)
	}
}

// An operation that stands still ends as a retryable error, not a server fault.
func TestS3OperationTimesOut(t *testing.T) {
	withS3Timeouts(t, time.Minute, 300*time.Millisecond)
	w := newS3Wire(t)
	w.storage.reset(func(ctx context.Context, _ int) error {
		<-ctx.Done()
		return ctx.Err()
	}, nil)
	if _, body := w.expect(t, "PUT", "/stuck", "content", 503); !strings.Contains(body, "<Code>SlowDown</Code>") {
		t.Fatal(body)
	}
	w.idle(t)
}

// One user must not be able to take all multipart capacity of the server.
func TestS3MultipartLimitsPerUser(t *testing.T) {
	w := newS3Wire(t)
	other := *w
	other.key = s3TestKey{ID: hex.EncodeToString(randBytes(16)), Secret: hex.EncodeToString(randBytes(32))}
	correctnessSQL(t, w.s, "INSERT INTO users (username,created_at) VALUES ('other',?)", time.Now().UTC())
	if err := w.s.db.InTx(t.Context(), func(tx *sql.Tx) error {
		return w.s.insertS3Credential(t.Context(), tx, 2, driveCredentialInfo{ID: other.key.ID, Label: "test", CreatedAt: time.Now().UTC()}, other.key.Secret)
	}); err != nil {
		t.Fatal(err)
	}
	initiate := func(w *s3Wire, want int) string {
		t.Helper()
		_, body := w.expect(t, "POST", "/big?uploads=", "", want)
		w.idle(t)
		var initiated struct{ UploadId string }
		_ = xml.Unmarshal([]byte(body), &initiated)
		return "/big?uploadId=" + initiated.UploadId
	}
	part := func(w *s3Wire, upload string, no, want int) {
		t.Helper()
		w.expect(t, "PUT", fmt.Sprintf("%s&partNumber=%d", upload, no), "part", want)
		<-w.status
		w.idle(t)
	}
	var uploads []string
	for range s3MaxUserUploads {
		uploads = append(uploads, initiate(w, 200))
	}
	initiate(w, 503)
	theirs := initiate(&other, 200)

	for no := 1; no <= s3MaxUserParts; no++ { // over all of the user's uploads
		part(w, uploads[no%2], no, 200)
	}
	part(w, uploads[2], 1, 503)
	part(w, uploads[1], 1, 200) // replaces one
	part(&other, theirs, 1, 200)
	w.expect(t, "DELETE", uploads[1], "", 204)
	w.idle(t)
	part(w, uploads[2], 1, 200)
	initiate(w, 200)
}
