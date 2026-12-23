package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestS3Rclone(t *testing.T) {
	rclone, err := exec.LookPath("rclone")
	if err != nil {
		skipWithoutTool(t, "rclone executable unavailable")
	}
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := newS3Fixture(t, database)
		t.Cleanup(func() { _ = f.stop() })
		var single, parts, complete, ranges, copies, paged atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch {
			case r.Method == "PUT" && q.Has("partNumber"):
				parts.Add(1)
			case r.Method == "POST" && q.Has("uploadId"):
				complete.Add(1)
			case r.Method == "PUT" && r.Header.Get("X-Amz-Copy-Source") != "":
				copies.Add(1)
			case r.Method == "PUT" && !strings.HasSuffix(r.URL.Path, "/drive"):
				single.Add(1)
			case r.Method == "GET" && r.Header.Get("Range") != "":
				ranges.Add(1)
			case r.Method == "GET" && q.Has("continuation-token"):
				paged.Add(1)
			}
			f.handler.ServeHTTP(w, r)
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		run := func(args ...string) []byte {
			t.Helper()
			cmd := exec.CommandContext(ctx, rclone, args...)
			cmd.Env = []string{
				"RCLONE_CONFIG=/dev/null", "RCLONE_CONFIG_TGDTEST_TYPE=s3", "RCLONE_CONFIG_TGDTEST_PROVIDER=Other",
				"RCLONE_CONFIG_TGDTEST_ENDPOINT=" + server.URL + "/s3", "RCLONE_CONFIG_TGDTEST_REGION=us-east-1",
				"RCLONE_CONFIG_TGDTEST_FORCE_PATH_STYLE=true", "RCLONE_CONFIG_TGDTEST_ACCESS_KEY_ID=" + f.key.ID,
				"RCLONE_CONFIG_TGDTEST_SECRET_ACCESS_KEY=" + f.key.Secret,
				"RCLONE_CONFIG_TGDTEST_UPLOAD_CUTOFF=5Mi", "RCLONE_CONFIG_TGDTEST_CHUNK_SIZE=5Mi",
				"RCLONE_CONFIG_TGDTEST_UPLOAD_CONCURRENCY=2", "RCLONE_CONFIG_TGDTEST_LIST_CHUNK=1",
				"RCLONE_CONFIG_TGDTEST_LIST_VERSION=2", "RCLONE_RETRIES=1", "RCLONE_LOW_LEVEL_RETRIES=1",
			}
			out, err := cmd.Output()
			if err != nil {
				var stderr []byte
				if exit, ok := err.(*exec.ExitError); ok {
					stderr = exit.Stderr
				}
				t.Fatalf("rclone %v: %v: %s", args, err, stderr)
			}
			return out
		}
		root := "tgdtest:drive"
		const key = "My files/space + & % Junqueiraâ\u0080\u0099s.epub"
		object := root + "/" + key
		small := bytes.Repeat([]byte("S3 single payload\n"), 1000)
		big := bytes.Repeat([]byte("S3 multipart payload\n"), 370000)
		local := filepath.Join(t.TempDir(), "source.bin")
		put := func(data []byte, remote string) {
			t.Helper()
			if err := os.WriteFile(local, data, 0600); err != nil {
				t.Fatal(err)
			}
			run("copyto", local, remote)
		}
		put(small, object)
		if got := run("cat", object); !bytes.Equal(got, small) {
			t.Fatal("rclone single-part round trip changed content")
		}
		put(big, object)
		if got := run("cat", object); !bytes.Equal(got, big) {
			t.Fatal("rclone multipart overwrite changed content")
		}
		if got := run("cat", object, "--offset", "5242878", "--count", "12"); !bytes.Equal(got, big[5242878:5242890]) {
			t.Fatal("rclone range crossed multipart boundary incorrectly")
		}
		copied := root + "/My files/copy.bin"
		run("copyto", object, copied)
		if got := run("cat", copied); !bytes.Equal(got, big) {
			t.Fatal("rclone server-side copy changed content")
		}
		if got := string(run("lsf", root, "--recursive")); !strings.Contains(got, "My files/copy.bin\n") ||
			!strings.Contains(got, key+"\n") {
			t.Fatalf("rclone listing returned %q", got)
		}
		run("deletefile", copied)
		if got := string(run("lsf", root, "--recursive")); strings.Contains(got, "copy.bin") {
			t.Fatalf("rclone still listed deleted object: %q", got)
		}
		if single.Load() != 1 || parts.Load() < 2 || complete.Load() != 1 || ranges.Load() == 0 || copies.Load() == 0 || paged.Load() == 0 {
			t.Fatalf("actual operations: single=%d parts=%d complete=%d range=%d copy=%d paginated=%d",
				single.Load(), parts.Load(), complete.Load(), ranges.Load(), copies.Load(), paged.Load())
		}
	})
}
