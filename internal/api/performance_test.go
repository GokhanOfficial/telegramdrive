package api

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

func performanceDrive(t testing.TB) (protocolDrive, *http.Cookie) {
	t.Helper()
	database, err := db.Open(t.Context(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	identity := testIdentity("owner", "user")
	cookie := sharedKratos().SignIn(sharedKratos().AddIdentity(identity))
	now := time.Now().UTC()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO users (username,created_at,kratos_id) VALUES ('owner',?,?)", now, identity.ID)
	exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<5000)
 INSERT INTO nodes (uid,user_id,parent_id,name,kind,size,created_at,modified_at)
 SELECT printf('%032x',i),1,CASE WHEN i<=20 THEN NULL ELSE 1+i%20 END,printf('item%d',i),
 CASE WHEN i<=20 THEN 'dir' ELSE 'file' END,CASE WHEN i<=20 THEN 0 ELSE 1 END,?,? FROM seq`, now, now)
	return protocolDrive{s: &server{db: database, config: &config.Config{Kratos: testKratos()},
		sessions: kratos.NewSessions(kratos.NewClient(sharedKratos().URL), nil)}, owner: 1}, cookie
}

func BenchmarkMetadata(b *testing.B) {
	d, cookie := performanceDrive(b)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/nodes/{id}", d.s.authenticated(d.s.getNode))
	mux.HandleFunc("GET /api/recent", d.s.authenticated(d.s.browse("recent")))
	for _, path := range []string{"/api/nodes/42", "/api/recent", "/dav/item1"} {
		b.Run(path, func(b *testing.B) {
			req := httptest.NewRequest("GET", path, nil)
			req.AddCookie(cookie)
			req.Header.Set("Depth", "1")
			if path == "/dav/item1" {
				req.Method = "PROPFIND"
			}
			for b.Loop() {
				w := httptest.NewRecorder()
				if req.Method == "PROPFIND" {
					d.propfind(w, req, []string{"item1"})
					if w.Code != 207 || !strings.Contains(w.Body.String(), "item5000") {
						b.Fatal(w.Code)
					}
				} else {
					mux.ServeHTTP(w, req)
					if w.Code != 200 {
						b.Fatal(w.Code)
					}
				}
			}
		})
	}
}

func encryptedFixture(t testing.TB) (*downloadReader, []byte) {
	t.Helper()
	plain := bytes.Repeat([]byte("abcd"), 3*tgcrypto.BlockSize/4+5)
	var key tgcrypto.MasterKey
	header, err := tgcrypto.NewFileHeader(key)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := tgcrypto.NewBlockEncrypter(key, header)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := tgcrypto.NewDecryptor(key, header)
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(plain))
	raw, err := enc.EncryptBlocks(header, plain, 0, size)
	if err != nil {
		t.Fatal(err)
	}
	return &downloadReader{ctx: t.Context(), size: size, cache: raw, decrypt: dec, parts: []downloadPart{{size: size, stored: int64(len(raw)), readers: []tg.AccountID{1}}}}, plain
}

func BenchmarkDownloadReaderEncrypted32K(b *testing.B) {
	for _, kb := range []int{32, 4} {
		b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
			r, plain := encryptedFixture(b)
			buf := make([]byte, kb<<10)
			b.SetBytes(int64(len(plain)))
			for b.Loop() {
				if _, err := r.Seek(0, io.SeekStart); err != nil {
					b.Fatal(err)
				}
				for off := 0; off < len(plain); {
					n, err := r.Read(buf)
					if err != nil || n == 0 {
						b.Fatal(n, err)
					}
					off += n
				}
			}
		})
	}
}

func TestDownloadBlockReuseAndFailure(t *testing.T) {
	r, plain := encryptedFixture(t)
	buf := make([]byte, 16)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(30, func() {
		if _, err := r.Read(buf); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Errorf("cached tiny reads allocated %g times", allocs)
	}
	r.cache[tgcrypto.HeaderSize+tgcrypto.BlockSize+tgcrypto.TagSize] ^= 1
	r.Seek(tgcrypto.BlockSize-1, io.SeekStart)
	if n, err := r.Read(buf); n != 0 || err == nil {
		t.Fatalf("cross-block read exposed %d bytes, err %v", n, err)
	}
	r.Seek(1, io.SeekStart)
	if _, err := io.ReadFull(r, buf); err != nil || !bytes.Equal(buf, plain[1:17]) {
		t.Fatalf("seek after authentication error: %v %x", err, buf)
	}
}

func TestMetadataPlans(t *testing.T) {
	d, _ := performanceDrive(t)
	check := func(label, query, want string, args ...any) {
		t.Helper()
		rows, err := d.s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var detail string
			var a, b, c int
			if err := rows.Scan(&a, &b, &c, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		result := strings.Join(plan, " | ")
		t.Log(label, result)
		if !strings.Contains(result, want) || strings.Contains(result, "TEMP B-TREE") ||
			(strings.Contains(result, "SCAN n") && label != "purge") ||
			(label == "recent" && !strings.Contains(result, "nodes_visible_dirs")) {
			t.Errorf("unexpected %s plan", label)
		}
	}
	check("auth", "SELECT id FROM users WHERE kratos_id = ?", "users_kratos_id", "")
	check("usage", "SELECT sum(size) FROM nodes WHERE user_id=?", "COVERING INDEX nodes_user_size", 1)
	root, args := childFilter(1, 0)
	check("root", "SELECT "+d.s.nodeFields()+root+" AND n.name=?", "name=?", append(args, "item1")...)
	child, args := childFilter(1, 1)
	check("child", "SELECT "+d.s.nodeFields()+child+" AND n.name=?", "nodes_sibling_name", append(args, "item40")...)
	check("recent", "SELECT "+d.s.nodeFields()+" FROM nodes n WHERE n.user_id=? AND n.trashed_at IS NULL AND n."+d.s.visiblePredicate()+" ORDER BY n.modified_at DESC,n.id DESC LIMIT 100", "nodes_recent", 1)
	check("walk", "SELECT n.id,n.name"+child+" AND n.id>? ORDER BY n.id LIMIT 200", "nodes_children", append(args, 1)...)
	check("purge", d.s.purgingQuery(), "nodes_purging", 0)
	check("caption", captionQuery(1), "sqlite_autoindex_file_parts_1", 0, 0, 1)
}

func TestDownloadWriterToMeter(t *testing.T) {
	r, plain := encryptedFixture(t)
	if _, ok := any(r).(io.WriterTo); !ok {
		t.Error("io.Copy cannot use the download fast path")
	}
	r.Seek(17, io.SeekStart)
	w := httptest.NewRecorder()
	meter := &downloadMeter{ResponseWriter: w}
	n, err := io.Copy(meter, r)
	if err != nil || n != int64(len(plain)-17) || meter.bytes != n || !bytes.Equal(w.Body.Bytes(), plain[17:]) {
		t.Fatalf("copy=%d meter=%d err=%v", n, meter.bytes, err)
	}
	r.Seek(1, io.SeekStart)
	meter = &downloadMeter{ResponseWriter: disconnectedWriter{httptest.NewRecorder(), func() {}}}
	n, err = io.Copy(meter, r)
	if err != io.ErrClosedPipe || n != 3 || meter.bytes != 3 || r.offset != 4 {
		t.Fatalf("disconnect: copy=%d meter=%d offset=%d err=%v", n, meter.bytes, r.offset, err)
	}
}

func TestPurgeTreeAcrossBatches(t *testing.T) {
	d, _ := performanceDrive(t)
	s := d.s
	correctnessSQL(t, s, "UPDATE nodes SET trashed_at=CURRENT_TIMESTAMP WHERE id=1 OR parent_id=1")
	var run sweep
	if err := errors.Join(s.purgeTree(t.Context(), &run, 1, 1), run.result()); err != nil {
		t.Fatal(err)
	}
	var left, other int
	if err := s.db.QueryRow("SELECT count(*) FROM nodes WHERE id=1 OR parent_id=1").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM nodes WHERE parent_id=2").Scan(&other); err != nil || other != 249 {
		t.Fatal(other, err)
	}
}

func TestPagePathsRespectTrash(t *testing.T) {
	d, _ := performanceDrive(t)
	s := d.s
	correctnessSQL(t, s, "UPDATE nodes SET parent_id=1 WHERE id=2")
	paths := make(pagePaths)
	if path, err := s.parentPath(t.Context(), 1, 2, false, paths); err != nil || path != "/item1/item2" {
		t.Fatal(path, err)
	}
	correctnessSQL(t, s, "UPDATE nodes SET trashed_at=CURRENT_TIMESTAMP WHERE id=1")
	if path, err := s.parentPath(t.Context(), 1, 2, false, make(pagePaths)); err != sql.ErrNoRows {
		t.Fatalf("new page resolved trashed ancestor: %q, %v", path, err)
	}
	if path, err := s.parentPath(t.Context(), 1, 2, true, make(pagePaths)); err != nil || path != "/item1/item2" {
		t.Fatal(path, err)
	}
}

func TestUploadBufferReuse(t *testing.T) {
	s := &server{pieceBuffers: newPiecePool(1)}
	if cap(s.pieceBuffers) == 0 {
		t.Skip("runtime memory limit too small for retention")
	}
	first := s.takePieceBuffers(8<<20, true)
	plain, stored, carry := first.set(1, true)
	plain[17] = 99
	stored = append(stored, 42)
	carry = append(carry, 7)
	if len(first.plain[1]) != 0 || len(stored) != 1 || len(carry) != 1 {
		t.Fatal("encrypted sets must share one plaintext buffer")
	}
	s.releasePieceBuffers(first)
	reused := s.takePieceBuffers(8<<20, false)
	if first != reused || reused.plain[0][17] != 0 || reused.stored[1] != nil || reused.carry[1][:1][0] != 0 {
		t.Fatal("buffers were not cleared and reused, or kept unused ciphertext")
	}
	s.releasePieceBuffers(reused)
	if buf := s.takePieceBuffers(12, true); buf.size != 12 || buf == first {
		t.Fatal("small upload retained a full segment")
	}
}
