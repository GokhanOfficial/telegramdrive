package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const archiveText = "Read me!\nRead me!\nRead me!\n"

func testArchive(t *testing.T, padding int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, item := range []struct {
		name   string
		method uint16
		data   string
	}{
		{"docs/", zip.Store, ""},
		{`/docs\notes.txt`, zip.Deflate, archiveText},
		{"../images/photo.png", zip.Store, "\x89PNG"},
		{"empty.txt", zip.Store, ""},
		{"index.html", zip.Deflate, "<p>text</p>"},
		{"vector.svg", zip.Store, "<svg/>"},
		{"padding", zip.Store, strings.Repeat("x", padding)},
	} {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: item.name, Method: item.method, Modified: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(item.data)); err != nil {
			t.Fatal(err)
		}
	}
	// The encrypted flag and unsupported method must be checked before decoding.
	for _, h := range []*zip.FileHeader{{Name: "locked", Flags: 1}, {Name: "other", Method: 93}} {
		if _, err := zw.CreateRaw(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArchiveHTTP(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := previewAPI(t, database)
		data := testArchive(t, 0)
		target := strings.TrimSuffix(uploadPreviewFile(t, database, h, c, "archive.zip", "", data), "/content") + "/archive"
		var listing struct {
			Format       string
			Total        int `json:"total_entries"`
			Truncated    bool
			Uncompressed uint64 `json:"total_uncompressed"`
			Compressed   uint64 `json:"total_compressed"`
			Entries      []struct {
				Index              int
				Name, Path, Method string
				Dir, Encrypted     bool
				Size               uint64
				Compressed         uint64 `json:"compressed_size"`
				Modified           string `json:"modified_at"`
			}
		}
		storageGet(t, h, c, target, &listing)
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil && err != zip.ErrInsecurePath {
			t.Fatal(err)
		}
		var compressed uint64
		for _, f := range zr.File {
			compressed += f.CompressedSize64
		}
		if listing.Format != "zip" || listing.Total != 9 || listing.Truncated || len(listing.Entries) != 9 ||
			listing.Uncompressed != uint64(len(archiveText)+4+11+6) || listing.Compressed != compressed {
			t.Fatalf("incorrect archive summary: %+v", listing)
		}
		e := listing.Entries
		if e[0].Path != "docs" || !e[0].Dir || e[1].Index != 1 || e[1].Path != "docs/notes.txt" || e[1].Name != "notes.txt" ||
			e[1].Method != "deflate" || e[1].Modified != "2026-12-01T10:00:00Z" || e[1].Size != uint64(len(archiveText)) ||
			e[1].Compressed != zr.File[1].CompressedSize64 || e[1].Encrypted || e[1].Dir ||
			e[2].Method != "store" || e[2].Size != 4 || e[2].Compressed != 4 || e[3].Size != 0 ||
			!e[7].Encrypted || e[8].Method != "method_93" {
			t.Fatalf("incorrect ZIP entries: %+v", e)
		}
		for _, tc := range []struct{ query, body, name, disposition string }{
			{"index=1", archiveText, "notes.txt", "attachment"},
			{"path=docs%2Fnotes.txt&inline=1", archiveText, "notes.txt", "inline"},
			{"index=2&inline=1&path=docs%2Fnotes.txt", "\x89PNG", "photo.png", "inline"},
			{"index=3", "", "empty.txt", "attachment"},
			{"index=4&inline=1", "<p>text</p>", "index.html", "attachment"},
			{"index=5&inline=1", "<svg/>", "vector.svg", "attachment"},
		} {
			out := phase1Request(t, h, c, "GET", target+"/entry?"+tc.query, "", 200, "")
			disp, params, err := mime.ParseMediaType(out.Header().Get("Content-Disposition"))
			if err != nil || disp != tc.disposition || params["filename"] != tc.name || out.Body.String() != tc.body ||
				out.Header().Get("X-Content-Type-Options") != "nosniff" || out.Header().Get("Cache-Control") != "private, no-store" {
				t.Errorf("%s: headers %v, payload %q", tc.query, out.Header(), out.Body)
			}
		}
		for _, tc := range []struct {
			query  string
			status int
			code   string
		}{
			{"", 400, "invalid_query"}, {"?index=abc", 400, "invalid_query"}, {"?index=&path=docs", 400, "invalid_query"},
			{"?index=-1", 404, "not_found"}, {"?index=18446744073709551616", 404, "not_found"}, {"?index=9", 404, "not_found"}, {"?path=missing", 404, "not_found"},
			{"?index=0", 400, "invalid_request"}, {"?index=7", 422, "encrypted_archive_entry"}, {"?index=8", 422, "invalid_archive"},
		} {
			phase1Request(t, h, c, "GET", target+"/entry"+tc.query, "", tc.status, tc.code)
		}
		other := signIn(t, h, "other", "user")
		nonZIP := strings.TrimSuffix(uploadPreviewFile(t, database, h, c, "bad.zip", "", []byte("not zip")), "/content") + "/archive"
		dir := storageNode(t, database, 1, nil, "folder", "dir", "", 0, false, time.Now().UTC())
		empty := storageNode(t, database, 1, nil, "empty.zip", "file", "", 0, false, time.Now().UTC())
		for _, suffix := range []string{"", "/entry?index=1"} {
			phase1Request(t, h, nil, "GET", target+suffix, "", 401, "unauthenticated")
			phase1Request(t, h, other, "GET", target+suffix, "", 404, "not_found")
			phase1Request(t, h, c, "GET", "/api/nodes/bad/archive"+suffix, "", 400, "invalid_id")
			phase1Request(t, h, c, "GET", fmt.Sprintf("/api/nodes/%d/archive", dir)+suffix, "", 400, "invalid_request")
			phase1Request(t, h, c, "GET", fmt.Sprintf("/api/nodes/%d/archive", empty)+suffix, "", 422, "invalid_archive")
			phase1Request(t, h, c, "GET", nonZIP+suffix, "", 422, "invalid_archive")
		}
	})
}

// More than 65,535 records makes archive/zip emit a ZIP64 end record.
func TestArchiveZIP64TruncatedListing(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, c := previewAPI(t, database)
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for i := range 65535 {
			if _, err := zw.CreateRaw(&zip.FileHeader{Name: fmt.Sprint(i)}); err != nil {
				t.Fatal(err)
			}
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: "last.txt", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("last")); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		target := strings.TrimSuffix(uploadPreviewFile(t, database, h, c, "large.zip", "", buf.Bytes()), "/content") + "/archive"
		var listing struct {
			Total      int `json:"total_entries"`
			Truncated  bool
			Size       int `json:"total_uncompressed"`
			Compressed int `json:"total_compressed"`
			Entries    []json.RawMessage
		}
		storageGet(t, h, c, target, &listing)
		if listing.Total != 65536 || !listing.Truncated || listing.Size != 4 || listing.Compressed != 4 || len(listing.Entries) != 10000 {
			t.Fatalf("ZIP64 summary: count %d, truncated %t, bytes %d/%d, returned %d", listing.Total, listing.Truncated, listing.Size, listing.Compressed, len(listing.Entries))
		}
		if got := phase1Request(t, h, c, "GET", target+"/entry?index=65535", "", 200, "").Body.String(); got != "last" {
			t.Fatalf("last entry = %q", got)
		}
	})
}

func TestArchiveRangeReads(t *testing.T) {
	for _, mode := range []string{"plain", "TGDE", "TGDE-multipart"} {
		encrypted := mode != "plain"
		t.Run(mode, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				s, storage := correctnessServer(t, database)
				if encrypted {
					key, err := tgcrypto.NewMasterKey()
					if err != nil {
						t.Fatal(err)
					}
					s.crypto.RequireUnlock = true
					s.unlockedKey = &key
					correctnessSQL(t, s, "UPDATE settings SET value_json = ? WHERE key = ?", `"enabled"`, encryptionSetting)
					correctnessSQL(t, s, "UPDATE channels SET is_vault_published = TRUE WHERE telegram_id = 100")
				}
				const split = 8 << 20
				padding := (6 << 20) + (256 << 10)
				if mode == "TGDE-multipart" {
					padding = split + (256 << 10)
				}
				data := testArchive(t, padding)
				u := correctnessUpload(t, s, "padded.zip", int64(len(data)))
				if mode == "TGDE-multipart" {
					// Split at a segment boundary so the directory and selected entry
					// live in separate messages without a 2 GiB test fixture.
					first := tgcrypto.StoredSize(split)
					correctnessSQL(t, s, `UPDATE upload_parts SET plain_size=?, stored_size=?, pieces_total=? WHERE upload_id=?`,
						split, first, (first+tg.PieceSize-1)/tg.PieceSize, u.ID)
					correctnessSQL(t, s, `INSERT INTO upload_parts
						(upload_id,part_no,tg_file_id,pieces_total,plain_offset,plain_size,stored_size,route_class)
						SELECT upload_id,2,?,1,?,?,?,route_class FROM upload_parts WHERE upload_id=?`,
						storage.NewUploadID(), split, u.Size-split, tgcrypto.StoredSize(u.Size)-first, u.ID)
				}
				parts, err := s.uploadParts(t.Context(), u.ID)
				if err != nil {
					t.Fatal(err)
				}
				for i := range parts {
					p := &parts[i]
					body := bytes.NewReader(data[p.Offset : p.Offset+p.Size])
					if err := s.storeChunk(t.Context(), u, p, len(parts), "owner", 0, p.Size, body, func() {}); err != nil {
						t.Fatal(err)
					}
				}
				n, err := s.finishUpload(t.Context(), u)
				if err != nil || n.Encrypted != encrypted {
					t.Fatalf("upload: %+v (%v)", n, err)
				}
				get := func(handler sessionHandler, suffix string) *httptest.ResponseRecorder {
					req := httptest.NewRequest("GET", "/api/nodes/"+n.ID+"/archive"+suffix, nil)
					req.SetPathValue("id", n.ID)
					out := httptest.NewRecorder()
					handler(out, req, user{ID: "1"}, "")
					return out
				}
				list, entry := s.withArchive(listArchive), s.withArchive(serveArchiveEntry)
				for _, tc := range []struct {
					handler  sessionHandler
					suffix   string
					maxBytes int64
				}{
					{list, "", tg.MaxReadLimit}, {entry, "/entry?index=1", 2 * tg.MaxReadLimit}, {entry, "/entry?path=docs/notes.txt", 2 * tg.MaxReadLimit},
				} {
					before := storage.Stats().Downloaded[1]
					out := get(tc.handler, tc.suffix)
					if out.Code != 200 || (tc.suffix != "" && out.Body.String() != archiveText) || (tc.suffix == "" && !strings.Contains(out.Body.String(), `"path":"docs/notes.txt"`)) {
						t.Fatalf("GET archive%s: %d %q", tc.suffix, out.Code, out.Body)
					}
					total := storage.Stats().Downloaded[1]
					read := total - before
					t.Logf("GET archive%s read %d bytes for %d-byte ZIP", tc.suffix, read, len(data))
					if read <= 0 || read > tc.maxBytes {
						t.Errorf("unexpected Telegram read size %d", read)
					}
					var recorded int64
					if err := database.QueryRowContext(t.Context(), "SELECT downloaded_bytes FROM user_bandwidth WHERE user_id = 1").Scan(&recorded); err != nil || recorded != total {
						t.Fatalf("bandwidth %d, Telegram returned %d (%v)", recorded, total, err)
					}
				}
				// Stop partway through the large stored entry. Buffering it before
				// the first write would fetch every window, even on disconnect.
				before := storage.Stats().Downloaded[1]
				func() {
					defer func() {
						if recovered := recover(); recovered != http.ErrAbortHandler {
							t.Fatalf("entry disconnect panic = %v", recovered)
						}
					}()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					req := httptest.NewRequestWithContext(ctx, "GET", "/api/nodes/"+n.ID+"/archive/entry?index=6", nil)
					req.SetPathValue("id", n.ID)
					entry(disconnectedWriter{httptest.NewRecorder(), cancel}, req, user{ID: "1"}, "")
				}()
				if read := storage.Stats().Downloaded[1] - before; read > 2*tg.MaxReadLimit {
					t.Fatalf("read %d bytes before first entry write", read)
				}
				storage.FailNext("ReadRange", tg.ErrForbidden)
				if out := get(list, ""); out.Code != 503 {
					t.Fatalf("storage failure: %d %s", out.Code, out.Body)
				}
				if encrypted {
					s.unlockedKey = nil
					for _, out := range []*httptest.ResponseRecorder{get(list, ""), get(entry, "/entry?index=1")} {
						if out.Code != 423 || !strings.Contains(out.Body.String(), "key_locked") {
							t.Fatalf("locked vault: %d %s", out.Code, out.Body)
						}
					}
				}
			})
		})
	}
}
