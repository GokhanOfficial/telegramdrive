package api

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
)

func TestUploadSpoolSharedLimits(t *testing.T) {
	spool := uploadSpool{config: config.SpoolConfig{Enabled: true, Dir: t.TempDir(), MaxBytes: 10}}
	open := func(value string) (*stagedUpload, error) {
		return spool.open(t.Context(), strings.NewReader(value), func() {})
	}
	first, err := open("1234567")
	if err != nil || first.size != 7 {
		t.Fatalf("open first spool: %+v, err=%v", first, err)
	}
	defer first.release()
	if _, err := open("1234"); !errors.Is(err, errSpoolFull) {
		t.Fatalf("aggregate byte cap: %v", err)
	}
	second, err := open("abc")
	if err != nil || second.size != 3 {
		t.Fatalf("failed spool leaked its reservation: %+v, err=%v", second, err)
	}
	defer second.release()
	if _, err := open(""); !errors.Is(err, errSpoolBusy) {
		t.Fatalf("concurrency cap: %v", err)
	}
	for _, item := range []struct {
		file *stagedUpload
		want string
	}{{first, "1234567"}, {second, "abc"}} {
		out, err := io.ReadAll(item.file.reader())
		if err != nil || string(out) != item.want {
			t.Fatalf("read spool: %q, %v", out, err)
		}
	}
	entries, err := os.ReadDir(spool.config.Dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("spool left directory entries: %v, %v", entries, err)
	}
}
