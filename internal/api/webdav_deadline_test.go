package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// Telegram may need longer than the client's read timeout after the last byte
// of a PUT arrived. That must not cancel the request, whether the body streams
// or is spooled because its size is unknown. A client that stops sending must
// still be cut off.
func TestWebDAVPutOutlivesTheReadTimeout(t *testing.T) {
	database, err := db.Open(t.Context(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	s, storage := pipelineServer(t, database)
	s.spool.config = config.SpoolConfig{Enabled: true, Dir: t.TempDir(), MaxBytes: 1 << 30}
	previous := davBodyTimeout
	davBodyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { davBodyTimeout = previous })

	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocolDrive{s: s, owner: 1, username: "owner"}.davPut(w, r, []string{r.URL.Path[1:]})
	}))
	t.Cleanup(web.Close)
	const size = 1 << 20 // a multiple of spoolBuffer: the spool sees no short read
	data := pipelinePayload(size, 4)
	put := func(t *testing.T, name string, length int64, body io.Reader) int {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), "PUT", web.URL+"/"+name, body)
		if err != nil {
			t.Fatal(err)
		}
		r.ContentLength = length
		resp, err := web.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	for name, length := range map[string]int64{"sized": size, "unsized": -1} {
		t.Run(name, func(t *testing.T) {
			storage.reset(nil, nil)
			stalled, stop := io.Pipe()
			t.Cleanup(func() { stop.Close() })
			if code := put(t, name, length, io.MultiReader(bytes.NewReader(data[:size/2]), stalled)); code != http.StatusRequestTimeout {
				t.Errorf("stalled client got %d, want 408", code)
			}
			storage.reset(func(ctx context.Context, _ int) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(4 * davBodyTimeout):
					return nil
				}
			}, nil)
			if code := put(t, name, length, bytes.NewReader(data)); code != http.StatusCreated {
				t.Errorf("slow Telegram answered %d, want 201", code)
			}
		})
	}
}
