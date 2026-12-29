package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// A client that keeps sending may take longer for a segment than the timeout,
// but one that stalls or only trickles gives its upload slot back.
func TestSlowUploadBodies(t *testing.T) {
	const timeout, size = time.Second, 4 << 20 // one segment
	previousDAV, previousChunk := davBodyTimeout, chunkBodyTimeout
	davBodyTimeout, chunkBodyTimeout = timeout, timeout
	t.Cleanup(func() { davBodyTimeout, chunkBodyTimeout = previousDAV, previousChunk })
	data := pipelinePayload(size, 13)
	for name, request := range map[string]func(*server) (path string, serve http.HandlerFunc){
		"WebDAV": func(s *server) (string, http.HandlerFunc) {
			return "/file", func(w http.ResponseWriter, r *http.Request) {
				protocolDrive{s: s, owner: 1, username: "owner"}.davPut(w, r, []string{"file"})
			}
		},
		"browser": func(s *server) (string, http.HandlerFunc) {
			id := strconv.FormatInt(correctnessUpload(t, s, "file", size).ID, 10)
			return "/?offset=0", func(w http.ResponseWriter, r *http.Request) {
				r.SetPathValue("id", id)
				r.SetPathValue("no", "1")
				s.putChunk(w, r, user{ID: "1", Username: "owner"}, "")
			}
		},
	} {
		for _, tc := range []struct {
			name string
			body func(*testing.T) io.Reader
			ok   bool
		}{
			{"steady", func(*testing.T) io.Reader {
				return &steadyReader{Reader: bytes.NewReader(data), block: 1 << 20, pause: 2 * timeout / 5}
			}, true},
			{"trickling", func(*testing.T) io.Reader {
				return &steadyReader{Reader: bytes.NewReader(data), block: 64 << 10, pause: timeout / 8}
			}, false},
			{"stalled", func(t *testing.T) io.Reader {
				stalled, stop := io.Pipe()
				t.Cleanup(func() { stop.Close() })
				return io.MultiReader(bytes.NewReader(data[:size/2]), stalled)
			}, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				database, err := db.Open(t.Context(), "sqlite", ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { database.Close() })
				s, _ := correctnessServer(t, database)
				path, serve := request(s)
				status := make(chan int, 1)
				web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					meter := &downloadMeter{ResponseWriter: w}
					serve(meter, r)
					status <- meter.status
				}))
				t.Cleanup(web.Close)
				r, err := http.NewRequestWithContext(t.Context(), "PUT", web.URL+path, tc.body(t))
				if err != nil {
					t.Fatal(err)
				}
				r.ContentLength = size
				// A client that is still writing may notice that the server hung
				// up before it reads the answer, so ask the server.
				if resp, err := web.Client().Do(r); err == nil {
					resp.Body.Close()
				}
				select {
				case got := <-status:
					if tc.ok != (got < 300) || !tc.ok && got != http.StatusRequestTimeout {
						t.Fatalf("answered %d", got)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("the upload was not cut off")
				}
				if len(s.uploadWork) != 0 {
					t.Fatal("the upload slot is still taken")
				}
			})
		}
	}
}
