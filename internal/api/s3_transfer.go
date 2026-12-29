package api

import (
	"io"
	"net/http"
	"time"
)

// s3PaceBytes is how much a client has to transfer within s3PaceTimeout.
const s3PaceBytes = 1 << 20

var (
	// s3PaceTimeout is how long the server waits for the client per
	// s3PaceBytes. Time spent on Telegram, disk or the database is free.
	s3PaceTimeout = time.Minute
	// s3OperationTimeout ends a request that made no progress for this long,
	// whatever it is waiting for.
	s3OperationTimeout = time.Hour
)

// s3Pace limits how long one direction of a transfer may wait for the client.
// A transfer may take as long as it needs while it keeps the minimum pace. A
// stalled or trickling client is cut off, because it occupies one of the few
// s3Requests or upload slots. Use it from one goroutine at a time.
type s3Pace struct {
	timeout     time.Duration
	left        time.Duration
	bytes       int64
	setDeadline func(time.Time) error
	progress    func()
}

func (p *s3Pace) transfer(buf []byte, do func([]byte) (int, error)) (int, error) {
	start := time.Now()
	_ = p.setDeadline(start.Add(p.left))
	n, err := do(buf)
	p.left -= time.Since(start)
	if p.bytes += int64(n); p.bytes >= s3PaceBytes {
		p.bytes, p.left = 0, p.timeout
		p.progress()
	}
	return n, err
}

type s3RequestBody struct {
	io.ReadCloser
	pace s3Pace
}

func (b *s3RequestBody) Read(p []byte) (int, error) {
	n, err := b.pace.transfer(p, b.ReadCloser.Read)
	if err == io.EOF {
		// From here on net/http watches the connection for a disconnect. A
		// deadline that expires during that read would cancel the request.
		_ = b.pace.setDeadline(time.Time{})
	}
	return n, err
}

// pacedBody returns the body of r with a limit on how long the server waits for
// it, see s3Pace. Do not assign it to r.Body: net/http must recognize its own
// body there, or it reads on from a stalled client after the response.
func pacedBody(w http.ResponseWriter, r *http.Request, timeout time.Duration) io.Reader {
	return &s3RequestBody{r.Body, s3Pace{timeout: timeout, left: timeout,
		setDeadline: http.NewResponseController(w).SetReadDeadline, progress: func() {}}}
}

type s3ResponseWriter struct {
	http.ResponseWriter
	pace s3Pace
}

func (w *s3ResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *s3ResponseWriter) Write(p []byte) (int, error) {
	return w.pace.transfer(p, w.ResponseWriter.Write)
}
