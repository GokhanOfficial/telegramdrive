package webui

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// compressible lists the types gzip shrinks. Fonts and images are compressed
// already.
var compressible = []string{".js", ".mjs", ".css", ".html", ".svg", ".json", ".webmanifest", ".wasm", ".txt", ".map"}

// gzipMinSize is the smallest file worth compressing: about one packet.
const gzipMinSize = 1400

// gzipCache keeps the compressed form of each embedded file after its first
// request. The files never change while the process runs, so the cache is
// bounded by the embedded UI.
type gzipCache struct {
	mu    sync.Mutex
	files map[string]*gzipFile
}

type gzipFile struct {
	once sync.Once
	data []byte // nil when compressing does not help
}

// serve answers with the gzip form of a file. It returns false, having written
// nothing, when the file must be sent as it is.
func (c *gzipCache) serve(w http.ResponseWriter, r *http.Request, name string, size int64, modified time.Time, read func() ([]byte, error)) bool {
	if size < gzipMinSize || !slices.Contains(compressible, strings.ToLower(path.Ext(name))) {
		return false
	}
	w.Header().Add("Vary", "Accept-Encoding")
	// Ranges count bytes of the plain file.
	if r.Header.Get("Range") != "" || !acceptsGzip(r.Header.Values("Accept-Encoding")) {
		return false
	}
	c.mu.Lock()
	f := c.files[name]
	if f == nil {
		f = &gzipFile{}
		c.files[name] = f
	}
	c.mu.Unlock()
	f.once.Do(func() {
		plain, err := read()
		if err != nil {
			return
		}
		var out bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&out, gzip.BestCompression) // the level is valid
		_, _ = zw.Write(plain)
		_ = zw.Close() // writing to a buffer does not fail
		if out.Len() < len(plain) {
			f.data = out.Bytes()
		}
	})
	if f.data == nil {
		return false
	}
	http.ServeContent(&gzipResponse{w, len(f.data)}, r, name, modified, bytes.NewReader(f.data))
	return true
}

// gzipResponse adjusts the headers of http.ServeContent, which knows nothing
// about the encoding: a range of the compressed bytes cannot be asked for, and
// only a full answer has the encoding and its length.
type gzipResponse struct {
	http.ResponseWriter
	size int
}

func (w *gzipResponse) WriteHeader(status int) {
	h := w.Header()
	h.Del("Accept-Ranges")
	if status == http.StatusOK {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.Itoa(w.size))
	}
	w.ResponseWriter.WriteHeader(status)
}

// acceptsGzip reports whether the Accept-Encoding values allow gzip. A name
// takes precedence over "*", and q=0 refuses it.
func acceptsGzip(values []string) bool {
	any := false
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			coding, params, _ := strings.Cut(strings.Join(strings.Fields(item), ""), ";")
			quality, found := strings.CutPrefix(strings.ToLower(params), "q=")
			q, err := strconv.ParseFloat(quality, 64)
			allowed := !found || (err == nil && q > 0)
			switch strings.ToLower(coding) {
			case "gzip", "x-gzip":
				return allowed
			case "*":
				any = allowed
			}
		}
	}
	return any
}
