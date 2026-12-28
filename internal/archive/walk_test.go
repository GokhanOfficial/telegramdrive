package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"
)

// A failure of the caller, such as an upload that found no account, says
// nothing about the archive and must reach the caller unchanged.
func TestWalkKeepsCallerErrors(t *testing.T) {
	storage := errors.New("storage unavailable")
	b := makeZip(t, "dir/file", 1, 16)
	begin := func(Info) error { return nil }
	for name, tc := range map[string]struct {
		begin func(Info) error
		visit Visit
		want  error
	}{
		"begin":             {func(Info) error { return storage }, func(Entry, io.Reader) error { return nil }, storage},
		"visit":             {begin, func(Entry, io.Reader) error { return fmt.Errorf("publish: %w", storage) }, storage},
		"archive error":     {begin, func(Entry, io.Reader) error { return fmt.Errorf("stage: %w", Disk) }, Disk},
		"entry left unread": {begin, func(Entry, io.Reader) error { return nil }, Invalid},
	} {
		if _, err := Walk(t.Context(), volumes("a.zip", b), limits, "", tc.begin, tc.visit); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
}

func TestSevenInspectDoesNotWaitForExtraction(t *testing.T) {
	previous := sevenInspectWait
	t.Cleanup(func() { sevenInspectWait = previous })
	sevenInspectWait = 10 * time.Millisecond
	b, err := os.ReadFile("testdata/plain.7z")
	if err != nil {
		t.Fatal(err)
	}
	extract := func(ctx context.Context, visit func()) error {
		_, err := Walk(ctx, volumes("plain.7z", b), limits, "", func(Info) error { return nil }, func(_ Entry, r io.Reader) error {
			visit()
			_, err := io.Copy(io.Discard, r)
			return err
		})
		return err
	}
	inspect := func(ctx context.Context) error {
		done := make(chan error, 1)
		go func() {
			_, err := Walk(ctx, volumes("plain.7z", b), limits, "", nil, nil)
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("inspection waits for the extraction")
			return nil
		}
	}

	started, finish, extracted := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		extracted <- extract(t.Context(), func() { close(started); <-finish })
	}()
	select {
	case <-started:
	case err := <-extracted:
		t.Fatalf("extraction ended early: %v", err)
	}
	if err := inspect(t.Context()); !errors.Is(err, Busy) {
		t.Errorf("inspection during an extraction = %v, want Busy", err)
	}
	// A client that leaves ends the wait at once, however long it could be.
	sevenInspectWait = time.Hour
	gone, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := inspect(gone); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("abandoned inspection = %v", err)
	}
	// A second extraction queues up instead of failing, until it is canceled.
	sevenInspectWait = time.Millisecond
	canceled := errors.New("job canceled")
	job, stop := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() { stop(canceled) })
	if err := extract(job, func() { t.Error("two extractions at once") }); !errors.Is(err, canceled) {
		t.Errorf("canceled extraction = %v", err)
	}

	close(finish)
	if err := <-extracted; err != nil {
		t.Fatal(err)
	}
	sevenInspectWait = 10 * time.Second
	if err := inspect(t.Context()); err != nil {
		t.Fatalf("inspection after the extraction: %v", err)
	}
}
