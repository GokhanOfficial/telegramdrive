package api

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

// zipEntry returns an archive with one deflated entry whose header claims to
// unpack to declared bytes.
func zipEntry(t *testing.T, content []byte, declared uint64) []byte {
	t.Helper()
	var packed, out bytes.Buffer
	fw, err := flate.NewWriter(&packed, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(&out)
	w, err := zw.CreateRaw(&zip.FileHeader{Name: "entry.txt", Method: zip.Deflate, CRC32: crc32.ChecksumIEEE(content),
		CompressedSize64: uint64(packed.Len()), UncompressedSize64: declared})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(packed.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestArchiveEntryGuard(t *testing.T) {
	zeros := make([]byte, 2<<20)               // packs about 1000 to 1
	noise := pipelinePayload(2<<20, 11)        // does not pack
	small := bytes.Repeat([]byte("ab"), 1<<18) // packs well, but is harmless
	for name, tc := range map[string]struct {
		content  []byte
		declared uint64
		query    string
		status   int // 0: aborted while streaming
	}{
		"honest":                   {noise, 2 << 20, "", 200},
		"small":                    {small, 1 << 19, "&inline=1", 200},
		"high ratio":               {zeros, 2 << 20, "", 422},
		"hidden size":              {zeros, 10, "", 0},
		"hidden size, low ratio":   {noise, 1 << 20, "", 0},
		"hidden size of a preview": {noise, 10, "&inline=1", 0},
	} {
		t.Run(name, func(t *testing.T) {
			data := zipEntry(t, tc.content, tc.declared)
			zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			aborted := func() (aborted bool) {
				defer func() {
					switch r := recover(); r {
					case nil:
					case http.ErrAbortHandler:
						aborted = true
					default:
						panic(r)
					}
				}()
				serveArchiveEntry(w, httptest.NewRequest("GET", "/entry?index=0"+tc.query, nil), zr)
				return false
			}()
			switch {
			case aborted != (tc.status == 0):
				t.Fatalf("aborted = %v, status %d", aborted, w.Code)
			case aborted && uint64(w.Body.Len()) > tc.declared:
				t.Fatalf("sent %d bytes of an entry of %d", w.Body.Len(), tc.declared)
			case !aborted && w.Code != tc.status:
				t.Fatalf("status %d: %.200s", w.Code, w.Body)
			case tc.status == 200 && !bytes.Equal(w.Body.Bytes(), tc.content):
				t.Fatal("content differs")
			case tc.status == 422 && !strings.Contains(w.Body.String(), "ratio_exceeded"):
				t.Fatalf("body %s", w.Body)
			}
		})
	}
}

// archive/zip stops an entry at its declared size by itself. The guard must not
// depend on that, and also bounds the ratio to the packed size.
func TestEntryGuardLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		guard    entryGuard
		min, max int64
	}{
		"size":  {entryGuard{limit: 100 << 10, packed: 1 << 40}, 0, 100 << 10},
		"ratio": {entryGuard{limit: 1 << 40, packed: 10 << 10}, 1 << 20, maxArchiveEntryRatio * 10 << 10},
	} {
		tc.guard.Reader = io.LimitReader(zeroReader{}, 8<<20)
		n, err := io.Copy(io.Discard, &tc.guard)
		if !errors.Is(err, zip.ErrFormat) || n < tc.min || n > tc.max {
			t.Errorf("%s: copied %d bytes, %v", name, n, err)
		}
	}
}

func TestArchivePreviewSlot(t *testing.T) {
	previous := archiveInspectWait
	t.Cleanup(func() { archiveInspectWait = previous })
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		data := testArchive(t, 0)
		u := correctnessUpload(t, s, "archive.zip", int64(len(data)))
		p := correctnessPart(t, s, u)
		if err := s.storeChunk(t.Context(), u, &p, 1, "owner", 0, u.Size, bytes.NewReader(data), func() {}); err != nil {
			t.Fatal(err)
		}
		n, err := s.finishUpload(t.Context(), u)
		if err != nil {
			t.Fatal(err)
		}
		var kept *zip.Reader
		get := func() *httptest.ResponseRecorder {
			r := httptest.NewRequest("GET", "/", nil)
			r.SetPathValue("id", n.ID)
			w := httptest.NewRecorder()
			s.withArchive(func(w http.ResponseWriter, r *http.Request, zr *zip.Reader) {
				if len(s.inspectSlot) != 0 {
					t.Error("the slot is held while the response is sent")
				}
				kept = zr
				listArchive(w, r, zr)
			})(w, r, user{ID: "1"}, "")
			return w
		}

		archiveInspectWait = 10 * time.Millisecond
		s.inspectSlot <- struct{}{}
		if w := get(); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "archive_busy") || w.Header().Get("Retry-After") == "" || kept != nil {
			t.Fatalf("busy: %d %v %s", w.Code, w.Header(), w.Body)
		}
		// A preview that finds the slot taken waits for it.
		archiveInspectWait = 10 * time.Second
		time.AfterFunc(20*time.Millisecond, func() { <-s.inspectSlot })
		if w := get(); w.Code != http.StatusOK || len(s.inspectSlot) != 0 {
			t.Fatalf("after the wait: %d %s, %d slots held", w.Code, w.Body, len(s.inspectSlot))
		}
		if _, err := kept.File[1].Open(); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("the download is still open after the response: %v", err)
		}
	})
}
