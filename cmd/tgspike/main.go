// Command tgspike measures Telegram behaviour that sets TelegramDrive's
// defaults (spec §16) against the live test environment (gotd.LoadLiveEnv)
// and appends one report section per experiment:
//
//	tgspike -run self,edit-caption -out docs/telegram-limits.md
//
// Document bytes come from a seeded PRNG, piece by piece, so nothing is
// buffered beyond the pieces in flight and resent pieces are byte-identical.
// Every message an experiment creates is tracked and deleted when it ends,
// also after an error, a panic in the experiment's own goroutine or a
// cancellation. Messages can still leak: a panic in a worker goroutine
// crashes the runner, a send whose response is lost (tg.ErrOutcomeUnknown)
// is never tracked, and SIGKILL skips the cleanup. The clean experiment
// detects leftovers but does not delete them. A FLOOD_WAIT longer than two
// minutes stops the experiment.
//
// The opt-in upload-conns experiment benchmarks bot upload.saveBigFilePart
// throughput over 0 (the main connection), 1, 2 or 4 connections of the home
// DC file pool (gotd.Config.UploadConnections) with 4 or 8 pieces in flight;
// it saves pieces only and posts no messages:
//
//	tgspike -run upload-conns -upload-conns 0,1,2,4 -upload-inflight 4,8 -out report.md
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
)

const (
	mib = 1 << 20
	// maxFloodWait is the longest FLOOD_WAIT waited out; a longer one stops
	// the experiment.
	maxFloodWait = 120 * time.Second
	// cleanupTimeout bounds the deletion of an experiment's messages.
	cleanupTimeout = 20 * time.Minute
)

func main() {
	runList := flag.String("run", "", "comma-separated experiments: "+strings.Join(names(), ","))
	out := flag.String("out", "", "report file to append sections to")
	seed := flag.Int64("seed", 20261203, "PRNG seed of the document bytes")
	tpMiB := flag.Int("throughput-mib", 128, "MiB uploaded per throughput configuration")
	cleanFrom := flag.Int("clean-from", 1, "clean: first message id to check besides 1 and 2 (ids below it were checked before)")
	wait := flag.Duration("retention-wait", 15*time.Minute, "partial-retention: wait between the two halves")
	connList := flag.String("upload-conns", "0,1,2,4", "upload-conns: home DC upload connections per run (0 = main connection)")
	inflightList := flag.String("upload-inflight", "4,8", "upload-conns: pieces in flight per run")
	flag.Parse()
	if *runList == "" || *out == "" {
		flag.Usage()
		os.Exit(2)
	}
	conns, err := parseCounts(*connList, 0, 16)
	if err != nil {
		log.Fatalf("-upload-conns: %v", err)
	}
	inflight, err := parseCounts(*inflightList, 1, 16)
	if err != nil {
		log.Fatalf("-upload-inflight: %v", err)
	}
	var todo []experiment
	for _, n := range strings.Split(*runList, ",") {
		e, ok := lookup(strings.TrimSpace(n))
		if !ok {
			log.Fatalf("unknown experiment %q (have %s)", n, strings.Join(names(), ","))
		}
		todo = append(todo, e)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	env, err := gotd.LoadLiveEnv(ctx, func(c *gotd.Config) {
		// Every FLOOD_WAIT reaches the runner, which records it.
		c.FloodWaitAbsorb = time.Nanosecond
		// The runner bounds concurrency itself; these only must not bind.
		c.MaxConcurrentPiecesBot = 16
		c.MaxConcurrentPiecesUser = 16
		c.MaxConcurrentReads = 8
	})
	if err != nil {
		log.Fatal(err)
	}
	defer env.Storage.Close()
	r := &runner{
		s: env.Storage, bot: env.Bot, user: env.User, peer: env.Peer,
		seed: *seed, throughputMiB: *tpMiB, retentionWait: *wait, cleanFrom: *cleanFrom,
		uploadConns: conns, uploadInflight: inflight, openUploadEnv: liveUploadEnv,
		created: make(map[tg.AccountID][]int),
	}
	failed := false
	for _, e := range todo {
		if ctx.Err() != nil {
			break
		}
		if !r.runExperiment(ctx, e, *out) {
			failed = true
		}
	}
	if failed || ctx.Err() != nil {
		os.Exit(1)
	}
}

type experiment struct {
	name string
	run  func(r *runner, ctx context.Context, sec *section) error
}

var experiments = []experiment{
	{"self", (*runner).self},
	{"access-hash", (*runner).accessHash},
	{"throughput", (*runner).throughput},
	{"premium-4g", (*runner).premium4G},
	{"edit-caption", (*runner).editCaption},
	{"copy", (*runner).copyDocs},
	{"small-files", (*runner).smallFiles},
	{"partial-retention", (*runner).partialRetention},
	{"clean", (*runner).clean},
	{"upload-conns", (*runner).uploadConnections},
}

func names() []string {
	var out []string
	for _, e := range experiments {
		out = append(out, e.name)
	}
	return out
}

func lookup(name string) (experiment, bool) {
	for _, e := range experiments {
		if e.name == name {
			return e, true
		}
	}
	return experiment{}, false
}

// section is the report text of one experiment.
type section struct{ strings.Builder }

func (s *section) printf(format string, args ...any) { fmt.Fprintf(s, format, args...) }

// runner holds the live environment and what the current experiment
// created and observed.
type runner struct {
	s             tg.Storage
	bot, user     tg.AccountID
	peer          tg.Peer
	seed          int64
	throughputMiB int
	retentionWait time.Duration
	cleanFrom     int
	// upload-conns: connection counts, pieces in flight, and how to open a
	// storage whose bot uploads through n home DC connections.
	uploadConns, uploadInflight []int
	openUploadEnv               func(ctx context.Context, conns int) (tg.Storage, tg.AccountID, func() error, error)

	mu      sync.Mutex
	created map[tg.AccountID][]int // messages to delete, by creating account
	floods  []floodEvent
	start   time.Time
}

type floodEvent struct {
	acct    string
	op      string
	seconds int
	at      time.Duration // since the experiment started
}

func (r *runner) name(acct tg.AccountID) string {
	if acct == r.bot {
		return "bot"
	}
	return "user"
}

// runExperiment runs e, deletes what it created and appends its section to
// the report. It reports whether the experiment and its cleanup succeeded.
func (r *runner) runExperiment(ctx context.Context, e experiment, out string) (ok bool) {
	r.mu.Lock()
	r.floods = nil
	r.start = time.Now()
	r.mu.Unlock()
	log.Printf("== %s", e.name)
	var body section
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		return e.run(r, ctx, &body)
	}()
	deleted, cerr := r.cleanup()
	took := time.Since(r.start).Round(time.Second)

	var sec section
	sec.printf("\n## %s\n\nRun %s UTC, took %s.\n\n", e.name, r.start.UTC().Format("2006-01-02 15:04"), took)
	sec.WriteString(body.String())
	if fl := r.floodSummary(); fl != "" {
		sec.printf("\nFLOOD_WAITs seen:\n\n%s", fl)
	}
	if err != nil {
		var fs *floodStop
		if errors.As(err, &fs) {
			sec.printf("\n**Stopped:** `%v`\n", err)
		} else {
			sec.printf("\n**Error:** `%v`\n", err)
		}
	}
	sec.printf("\nCleanup: deleted %d message(s)", deleted)
	if cerr != nil {
		sec.printf("; **cleanup error:** `%v`", cerr)
	}
	sec.printf(".\n")

	f, ferr := os.OpenFile(out, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if ferr == nil {
		_, ferr = f.WriteString(sec.String())
		if cerr := f.Close(); ferr == nil {
			ferr = cerr
		}
	}
	if ferr != nil {
		log.Printf("write report: %v\n%s", ferr, sec.String())
	}
	log.Printf("== %s done in %s (err=%v, cleanup err=%v)", e.name, took, err, cerr)
	return err == nil && cerr == nil && ferr == nil
}

// Flood waits.

// floodStop: a FLOOD_WAIT above maxFloodWait stopped the experiment.
type floodStop struct {
	acct, op string
	seconds  int
}

func (e *floodStop) Error() string {
	return fmt.Sprintf("%s %s: FLOOD_WAIT_%d (> %s): experiment stopped instead of waiting", e.acct, e.op, e.seconds, maxFloodWait)
}

// call runs fn, waiting out and recording FLOOD_WAITs of at most
// maxFloodWait and retrying; a longer one is a *floodStop.
func (r *runner) call(ctx context.Context, acct tg.AccountID, op string, fn func() error) error {
	for {
		err := fn()
		var fw tg.FloodWait
		if !errors.As(err, &fw) {
			return err
		}
		r.mu.Lock()
		r.floods = append(r.floods, floodEvent{r.name(acct), op, fw.Seconds, time.Since(r.start)})
		r.mu.Unlock()
		log.Printf("%s %s: FLOOD_WAIT_%d", r.name(acct), op, fw.Seconds)
		d := time.Duration(fw.Seconds) * time.Second
		if d > maxFloodWait {
			return &floodStop{r.name(acct), op, fw.Seconds}
		}
		if err := sleep(ctx, d+500*time.Millisecond); err != nil {
			return err
		}
	}
}

func (r *runner) floodsOf(acct string) []floodEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []floodEvent
	for _, f := range r.floods {
		if f.acct == acct {
			out = append(out, f)
		}
	}
	return out
}

func (r *runner) floodSummary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, f := range r.floods {
		fmt.Fprintf(&b, "- %s `%s`: FLOOD_WAIT_%d at +%s\n", f.acct, f.op, f.seconds, f.at.Round(time.Second))
	}
	return b.String()
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Messages created, and their cleanup.

func (r *runner) track(acct tg.AccountID, ids ...int) {
	r.mu.Lock()
	r.created[acct] = append(r.created[acct], ids...)
	r.mu.Unlock()
}

func (r *runner) untrack(acct tg.AccountID, ids ...int) {
	r.mu.Lock()
	r.created[acct] = slices.DeleteFunc(r.created[acct], func(id int) bool { return slices.Contains(ids, id) })
	r.mu.Unlock()
}

// deleteNow deletes messages of acct right away (waiting out any
// FLOOD_WAIT: messages must not be left behind) and untracks them.
func (r *runner) deleteNow(ctx context.Context, acct tg.AccountID, ids []int) error {
	for start := 0; start < len(ids); start += tg.MaxDeleteIDs {
		batch := ids[start:min(len(ids), start+tg.MaxDeleteIDs)]
		for {
			err := r.s.DeleteMessages(ctx, acct, r.peer.ChannelID, batch)
			var fw tg.FloodWait
			if errors.As(err, &fw) {
				log.Printf("%s delete: FLOOD_WAIT_%d, waiting", r.name(acct), fw.Seconds)
				if err := sleep(ctx, time.Duration(fw.Seconds)*time.Second+time.Second); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return fmt.Errorf("delete %v as %s: %w", batch, r.name(acct), err)
			}
			break
		}
		r.untrack(acct, batch...)
	}
	return nil
}

// cleanup deletes every tracked message, with a context of its own so that
// it also runs after a cancellation. It covers errors and panics of the
// experiment's own goroutine only; untracked messages (lost send responses,
// worker panics, SIGKILL) leak and are only detected by clean.
func (r *runner) cleanup() (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	r.mu.Lock()
	todo := make(map[tg.AccountID][]int, len(r.created))
	for acct, ids := range r.created {
		todo[acct] = slices.Clone(ids)
	}
	r.mu.Unlock()
	n := 0
	var errs []error
	for acct, ids := range todo {
		if len(ids) == 0 {
			continue
		}
		if err := r.deleteNow(ctx, acct, ids); err != nil {
			errs = append(errs, err)
			continue
		}
		log.Printf("cleanup: %s deleted %v", r.name(acct), ids)
		n += len(ids)
	}
	return n, errors.Join(errs...)
}

// Document bytes.

// doc is a generated document: piece i is ChaCha8(seed, i).
type doc struct {
	seed int64
	size int64
}

func (d doc) pieces() int { return int((d.size + tg.PieceSize - 1) / tg.PieceSize) }

func (d doc) pieceLen(i int) int {
	if i < d.pieces()-1 {
		return tg.PieceSize
	}
	return int(d.size - int64(i)*tg.PieceSize)
}

// piece fills buf (at least tg.PieceSize bytes) with piece i.
func (d doc) piece(buf []byte, i int) []byte {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[0:], uint64(d.seed))
	binary.LittleEndian.PutUint64(key[8:], uint64(i))
	b := buf[:d.pieceLen(i)]
	_, _ = rand.NewChaCha8(key).Read(b)
	return b
}

// window returns the bytes [off, off+n) of the document (cut at its end),
// built in out using tmp (tg.PieceSize bytes) as scratch.
func (d doc) window(out, tmp []byte, off int64, n int) []byte {
	end := min(d.size, off+int64(n))
	out = out[:0]
	for p := int(off / tg.PieceSize); int64(p)*tg.PieceSize < end; p++ {
		b := d.piece(tmp, p)
		ps := int64(p) * tg.PieceSize
		lo := max(off, ps) - ps
		hi := min(end, ps+int64(len(b))) - ps
		out = append(out, b[lo:hi]...)
	}
	return out
}

// uploadPieces saves the given pieces of d with conc concurrent senders.
func (r *runner) uploadPieces(ctx context.Context, acct tg.AccountID, d doc, uploadID int64, idxs []int, conc int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
	)
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, tg.PieceSize)
			for i := range jobs {
				data := d.piece(buf, i)
				err := r.call(ctx, acct, "upload.saveBigFilePart", func() error {
					return r.s.SavePiece(ctx, acct, uploadID, i, d.pieces(), data)
				})
				if err != nil {
					once.Do(func() { first = err; cancel() })
				}
			}
		}()
	}
feed:
	for _, i := range idxs {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

func allPieces(d doc) []int {
	idxs := make([]int, d.pieces())
	for i := range idxs {
		idxs[i] = i
	}
	return idxs
}

// sendDoc turns the upload of d into a message and tracks it.
func (r *runner) sendDoc(ctx context.Context, acct tg.AccountID, uploadID int64, d doc, fileName, caption string) (tg.Message, error) {
	var m tg.Message
	err := r.call(ctx, acct, "messages.sendMedia", func() error {
		var err error
		m, err = r.s.SendDocument(ctx, acct, r.peer, uploadID, d.pieces(), fileName, caption)
		return err
	})
	if err != nil {
		return tg.Message{}, err
	}
	r.track(acct, m.Ref.MessageID)
	return m, nil
}

// postDoc uploads and sends d.
func (r *runner) postDoc(ctx context.Context, acct tg.AccountID, d doc, fileName, caption string, conc int) (tg.Message, error) {
	id := r.s.NewUploadID()
	if err := r.uploadPieces(ctx, acct, d, id, allPieces(d), conc); err != nil {
		return tg.Message{}, err
	}
	return r.sendDoc(ctx, acct, id, d, fileName, caption)
}

// readDoc reads the whole document in 1 MiB windows with conc parallel
// readers and checks the bytes; it returns the windows that differed.
func (r *runner) readDoc(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, d doc, conc int) (bad int, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	windows := int((d.size + mib - 1) / mib)
	jobs := make(chan int)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			want := make([]byte, 0, mib)
			tmp := make([]byte, tg.PieceSize)
			for k := range jobs {
				off := int64(k) * mib
				var got []byte
				err := r.call(ctx, acct, "upload.getFile", func() error {
					var err error
					got, err = r.s.ReadRange(ctx, acct, ref, off, mib)
					return err
				})
				mu.Lock()
				if err != nil {
					if first == nil {
						first = fmt.Errorf("read window %d: %w", k, err)
						cancel()
					}
				} else if !bytes.Equal(got, d.window(want, tmp, off, mib)) {
					bad++
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for k := range windows {
		select {
		case jobs <- k:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if first != nil {
		return bad, first
	}
	return bad, ctx.Err()
}

func mibps(n int64, d time.Duration) float64 { return float64(n) / mib / d.Seconds() }

func errText(err error) string {
	if err == nil {
		return "ok"
	}
	return "`" + strings.ReplaceAll(err.Error(), "|", "\\|") + "`"
}

func (r *runner) accounts() []tg.AccountID { return []tg.AccountID{r.bot, r.user} }

// Experiments.

func (r *runner) self(ctx context.Context, sec *section) error {
	sec.printf("| account | Bot | Premium | username set |\n|---|---|---|---|\n")
	for _, acct := range r.accounts() {
		var info tg.SelfInfo
		err := r.call(ctx, acct, "users.getUsers", func() error {
			var err error
			info, err = r.s.Self(ctx, acct)
			return err
		})
		if err != nil {
			return fmt.Errorf("%s Self: %w", r.name(acct), err)
		}
		// Ids and usernames are not written to the report.
		sec.printf("| %s | %v | %v | %v |\n", r.name(acct), info.Bot, info.Premium, info.Username != "")
	}
	return nil
}

func (r *runner) accessHash(ctx context.Context, sec *section) error {
	sec.printf("Established in Tasks 3–4, not re-run: the bot resolves the test channel with " +
		"`InputChannel{ChannelID, AccessHash: 0}` (channels.getChannels accepts hash 0 for bots that " +
		"administer the channel), so bots need no hash learned from updates. User sessions resolve " +
		"the hash from messages.getDialogs.\n")
	return nil
}

func (r *runner) premium4G(ctx context.Context, sec *section) error {
	var info tg.SelfInfo
	err := r.call(ctx, r.user, "users.getUsers", func() error {
		var err error
		info, err = r.s.Self(ctx, r.user)
		return err
	})
	if err != nil {
		return fmt.Errorf("user Self: %w", err)
	}
	if !info.Premium {
		sec.printf("**Skipped: no Premium session** (user `Self().Premium = false`); nothing uploaded. " +
			"Spike 6 (a bot reading the last 1 MiB of a > 2000 MiB document uploaded by a Premium " +
			"session) is skipped for the same reason. Established in Task 4: a non-Premium account " +
			"gets `FILE_PARTS_INVALID` from upload.saveBigFilePart for totals above 4000 pieces.\n")
		return nil
	}
	sec.printf("The user session is Premium, but this runner does not implement the 2,600 MiB upload " +
		"(controller ruling P10 assumed no Premium session); not run.\n")
	return nil
}

func (r *runner) editCaption(ctx context.Context, sec *section) error {
	sec.printf("A 4 KiB document per account, then 5 caption edits back to back (messages.editMessage).\n\n")
	sec.printf("| account | edit | latency | result |\n|---|---|---|---|\n")
	for n, acct := range r.accounts() {
		d := doc{r.seed + 100 + int64(n), 4096}
		m, err := r.postDoc(ctx, acct, d, "tgspike-edit.bin", "tgspike edit-caption v0", 1)
		if err != nil {
			return fmt.Errorf("%s post: %w", r.name(acct), err)
		}
		for i := 1; i <= 5; i++ {
			caption := fmt.Sprintf("tgspike edit-caption v%d", i)
			t0 := time.Now()
			err := r.call(ctx, acct, "messages.editMessage", func() error {
				return r.s.EditCaption(ctx, acct, m.Ref, caption)
			})
			sec.printf("| %s | %d | %s | %s |\n", r.name(acct), i, time.Since(t0).Round(time.Millisecond), errText(err))
			var fs *floodStop
			if errors.As(err, &fs) {
				return err
			}
		}
		got, err := r.s.GetMessages(ctx, acct, r.peer.ChannelID, []int{m.Ref.MessageID})
		if err != nil || len(got) != 1 {
			return fmt.Errorf("%s read back: %v (%d messages)", r.name(acct), err, len(got))
		}
		sec.printf("| %s | final caption | | %q |\n", r.name(acct), got[0].Caption)
	}
	return nil
}

func (r *runner) copyDocs(ctx context.Context, sec *section) error {
	const size = 64 << 10
	src := map[tg.AccountID]doc{r.bot: {r.seed + 200, size}, r.user: {r.seed + 201, size}}
	orig := map[tg.AccountID]tg.Message{}
	for _, acct := range r.accounts() {
		m, err := r.postDoc(ctx, acct, src[acct], "tgspike-copy.bin", "tgspike copy source", 1)
		if err != nil {
			return fmt.Errorf("%s post: %w", r.name(acct), err)
		}
		orig[acct] = m
	}
	sec.printf("A 64 KiB document uploaded by each account; the other account copies it " +
		"(CopyDocument: channels.getMessages + messages.sendMedia with inputMediaDocument), " +
		"reads the copy, then the source is deleted and the copy read again.\n\n")
	sec.printf("| copier | source uploaded by | copy | read copy | read after source deleted |\n|---|---|---|---|---|\n")
	other := map[tg.AccountID]tg.AccountID{r.bot: r.user, r.user: r.bot}
	type result struct {
		copier tg.AccountID
		copy   tg.Message
		err    error
		read   string
	}
	var results []result
	for _, copier := range r.accounts() {
		owner := other[copier]
		var c tg.Message
		err := r.call(ctx, copier, "messages.sendMedia(copy)", func() error {
			var err error
			c, err = r.s.CopyDocument(ctx, copier, orig[owner].Ref, r.peer, "tgspike copy")
			return err
		})
		res := result{copier: copier, copy: c, err: err, read: "-"}
		if err == nil {
			r.track(copier, c.Ref.MessageID)
			res.read = r.checkRead(ctx, copier, c.Ref, src[owner])
		}
		results = append(results, res)
	}
	for _, acct := range r.accounts() {
		if err := r.deleteNow(ctx, acct, []int{orig[acct].Ref.MessageID}); err != nil {
			return err
		}
	}
	// Failures are recorded in the table first, then fail the experiment.
	var errs []error
	for _, res := range results {
		after := "-"
		if res.err == nil {
			after = r.checkRead(ctx, res.copier, res.copy.Ref, src[other[res.copier]])
		}
		sec.printf("| %s | %s | %s | %s | %s |\n", r.name(res.copier), r.name(other[res.copier]), errText(res.err), res.read, after)
		switch {
		case res.err != nil:
			errs = append(errs, fmt.Errorf("%s copy: %w", r.name(res.copier), res.err))
		case res.read != readOK || after != readOK:
			errs = append(errs, fmt.Errorf("%s copy: read %q, after source deleted %q", r.name(res.copier), res.read, after))
		}
	}
	return errors.Join(errs...)
}

// readOK is checkRead's outcome for a read whose bytes match.
const readOK = "ok, bytes match"

// checkRead reads a small document whole and describes the outcome.
func (r *runner) checkRead(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, d doc) string {
	bad, err := r.readDoc(ctx, acct, ref, d, 1)
	switch {
	case err != nil:
		return errText(err)
	case bad > 0:
		return "bytes differ"
	}
	return readOK
}

func (r *runner) smallFiles(ctx context.Context, sec *section) error {
	const count = 60
	sec.printf("%d one-piece documents (4 KiB) per account, sent back to back "+
		"(upload.saveBigFilePart + messages.sendMedia each), bot first, then user. "+
		"FLOOD_WAITs up to %s are waited out and counted in the time.\n\n", count, maxFloodWait)
	sec.printf("| account | sent | elapsed | messages/min | FLOOD_WAITs (s) | first FLOOD_WAIT after | send latency p50 / p90 / max |\n|---|---|---|---|---|---|---|\n")
	for n, acct := range r.accounts() {
		t0 := time.Now()
		var lat []time.Duration
		sent := 0
		firstFlood := -1
		before := len(r.floodsOf(r.name(acct)))
		var runErr error
		for i := range count {
			d := doc{r.seed + 1000 + int64(n)*count + int64(i), 4096}
			ts := time.Now()
			_, err := r.postDoc(ctx, acct, d, fmt.Sprintf("tgspike-small-%02d.bin", i), fmt.Sprintf("tgspike small %d", i), 1)
			if err != nil {
				runErr = fmt.Errorf("%s message %d: %w", r.name(acct), i, err)
				break
			}
			lat = append(lat, time.Since(ts))
			sent++
			if firstFlood < 0 && len(r.floodsOf(r.name(acct))) > before {
				firstFlood = i
			}
		}
		elapsed := time.Since(t0)
		var waits []string
		for _, f := range r.floodsOf(r.name(acct)) {
			waits = append(waits, fmt.Sprint(f.seconds))
		}
		ff := "none"
		if firstFlood >= 0 {
			ff = fmt.Sprintf("%d messages", firstFlood)
		}
		slices.Sort(lat)
		sec.printf("| %s | %d | %s | %.1f | %s | %s | %s |\n", r.name(acct), sent, elapsed.Round(100*time.Millisecond),
			float64(sent)/elapsed.Minutes(), orNone(strings.Join(waits, ", ")), ff, pct(lat))
		if runErr != nil {
			return runErr
		}
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func pct(l []time.Duration) string {
	if len(l) == 0 {
		return "-"
	}
	at := func(p float64) time.Duration { return l[min(len(l)-1, int(p*float64(len(l))))].Round(time.Millisecond) }
	return fmt.Sprintf("%s / %s / %s", at(0.5), at(0.9), l[len(l)-1].Round(time.Millisecond))
}

func (r *runner) throughput(ctx context.Context, sec *section) error {
	size := int64(r.throughputMiB) * mib
	sec.printf("Upload: %d MiB (%d pieces) per configuration with N concurrent upload.saveBigFilePart "+
		"senders, per account (one gotd client per account; pieces share its main connection). "+
		"The last upload of each account is sent as a document and read back whole in 1 MiB "+
		"windows (upload.getFile on the file-DC pool) with P parallel reads; every window is checked.\n\n",
		r.throughputMiB, doc{0, size}.pieces())
	sec.printf("| account | op | concurrency | time | MiB/s | FLOOD_WAITs | result |\n|---|---|---|---|---|---|---|\n")
	docs := map[tg.AccountID]tg.Message{}
	d := doc{r.seed + 300, size}
	for _, acct := range r.accounts() {
		var last int64
		for _, conc := range []int{1, 4, 8, 16} {
			id := r.s.NewUploadID()
			before := len(r.floodsOf(r.name(acct)))
			t0 := time.Now()
			err := r.uploadPieces(ctx, acct, d, id, allPieces(d), conc)
			took := time.Since(t0)
			fw := len(r.floodsOf(r.name(acct))) - before
			sec.printf("| %s | upload | %d | %s | %.2f | %d | %s |\n", r.name(acct), conc, took.Round(100*time.Millisecond), mibps(size, took), fw, errText(err))
			if err != nil {
				return fmt.Errorf("%s upload x%d: %w", r.name(acct), conc, err)
			}
			last = id
		}
		m, err := r.sendDoc(ctx, acct, last, d, "tgspike-throughput.bin", "tgspike throughput")
		if err != nil {
			return fmt.Errorf("%s send: %w", r.name(acct), err)
		}
		docs[acct] = m
	}
	type readCase struct {
		reader, owner tg.AccountID
		conc          int
	}
	cases := []readCase{
		{r.bot, r.bot, 1}, {r.bot, r.bot, 4}, {r.bot, r.bot, 8},
		{r.user, r.user, 1}, {r.user, r.user, 4}, {r.user, r.user, 8},
		{r.bot, r.user, 8}, // downloads prefer bots: a bot reading the user's upload
	}
	// Read failures are recorded in the table first, then fail the
	// experiment; only a FLOOD_WAIT stop ends it early.
	var errs []error
	for _, c := range cases {
		before := len(r.floodsOf(r.name(c.reader)))
		t0 := time.Now()
		bad, err := r.readDoc(ctx, c.reader, docs[c.owner].Ref, d, c.conc)
		took := time.Since(t0)
		res := errText(err)
		if err == nil && bad > 0 {
			res = fmt.Sprintf("%d windows differ", bad)
		}
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s read x%d of %s's upload: %w", r.name(c.reader), c.conc, r.name(c.owner), err))
		case bad > 0:
			errs = append(errs, fmt.Errorf("%s read x%d of %s's upload: %s", r.name(c.reader), c.conc, r.name(c.owner), res))
		}
		op := "read own"
		if c.reader != c.owner {
			op = "read " + r.name(c.owner) + "'s"
		}
		fw := len(r.floodsOf(r.name(c.reader))) - before
		sec.printf("| %s | %s | %d | %s | %.2f | %d | %s |\n", r.name(c.reader), op, c.conc, took.Round(100*time.Millisecond), mibps(size, took), fw, res)
		var fs *floodStop
		if errors.As(err, &fs) {
			return err
		}
	}
	return errors.Join(errs...)
}

func (r *runner) partialRetention(ctx context.Context, sec *section) error {
	sec.printf("Per account (both at once): a 10 MiB upload (20 pieces); pieces 0–9 saved, then a "+
		"wait of %s, then pieces 10–19 saved and the document sent and read back.\n\n", r.retentionWait)
	sec.printf("| account | first half saved | second half saved | send | read back |\n|---|---|---|---|---|\n")
	type result struct {
		first, second time.Time
		send, read    string
		err           error
	}
	results := make([]result, 2)
	var wg sync.WaitGroup
	for n, acct := range r.accounts() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := &results[n]
			d := doc{r.seed + 400 + int64(n), 10 * mib}
			id := r.s.NewUploadID()
			res.send, res.read = "-", "-"
			if res.err = r.uploadPieces(ctx, acct, d, id, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, 4); res.err != nil {
				return
			}
			res.first = time.Now()
			log.Printf("%s: first half saved; waiting %s", r.name(acct), r.retentionWait)
			if res.err = sleep(ctx, r.retentionWait); res.err != nil {
				return
			}
			if res.err = r.uploadPieces(ctx, acct, d, id, []int{10, 11, 12, 13, 14, 15, 16, 17, 18, 19}, 4); res.err != nil {
				return
			}
			res.second = time.Now()
			m, err := r.sendDoc(ctx, acct, id, d, "tgspike-retention.bin", "tgspike partial-retention")
			res.send = errText(err)
			if err != nil {
				return
			}
			bad, err := r.readDoc(ctx, acct, m.Ref, d, 4)
			res.read = errText(err)
			if err == nil && bad > 0 {
				res.read = fmt.Sprintf("%d windows differ", bad)
			}
		}()
	}
	wg.Wait()
	var errs []error
	for n, acct := range r.accounts() {
		res := results[n]
		gap := "-"
		if !res.second.IsZero() {
			gap = "+" + res.second.Sub(res.first).Round(time.Second).String()
		}
		first := "-"
		if !res.first.IsZero() {
			first = res.first.UTC().Format("15:04:05")
		}
		sec.printf("| %s | %s | %s | %s | %s |\n", r.name(acct), first, gap, res.send, res.read)
		if res.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.name(acct), res.err))
		}
	}
	return errors.Join(errs...)
}

// clean checks that only the pre-existing messages 1 and 2 remain. It uses
// the bot (sparing the owner's account) and asks for ids 1, 2 and
// cleanFrom..top, the ids assigned since a baseline check, one batch of 100
// per call so that a FLOOD_WAIT retries only that batch.
func (r *runner) clean(ctx context.Context, sec *section) error {
	top, err := tg.ProbeTopMessageID(ctx, r.s, r.bot, r.peer)
	if err != nil {
		return fmt.Errorf("probe top message id: %w", err)
	}
	ids := []int{1, 2}
	for id := max(3, r.cleanFrom); id <= top; id++ {
		ids = append(ids, id)
	}
	var left []int
	for start := 0; start < len(ids); start += tg.MaxDeleteIDs {
		batch := ids[start:min(len(ids), start+tg.MaxDeleteIDs)]
		var msgs []tg.Message
		err = r.call(ctx, r.bot, "channels.getMessages", func() error {
			var err error
			msgs, err = r.s.GetMessages(ctx, r.bot, r.peer.ChannelID, batch)
			return err
		})
		if err != nil {
			return fmt.Errorf("list messages: %w", err)
		}
		for _, m := range msgs {
			left = append(left, m.Ref.MessageID)
		}
	}
	sec.printf("Highest message id ever assigned: %d. Checked ids 1, 2 and %d..%d. Messages left in the test channel: %v.\n",
		top, max(3, r.cleanFrom), top, left)
	if !slices.Equal(left, []int{1, 2}) {
		return fmt.Errorf("channel not clean: messages %v remain (want [1 2])", left)
	}
	return nil
}

// parseCounts parses a comma-separated list of integers within [lo, hi].
func parseCounts(list string, lo, hi int) ([]int, error) {
	var out []int
	for _, field := range strings.Split(list, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil || n < lo || n > hi {
			return nil, fmt.Errorf("%q is not a number in %d..%d", field, lo, hi)
		}
		out = append(out, n)
	}
	return out, nil
}

// liveUploadEnv opens a separate live storage whose bot saves pieces through
// conns home DC file connections (0: the main connection).
func liveUploadEnv(ctx context.Context, conns int) (tg.Storage, tg.AccountID, func() error, error) {
	env, err := gotd.LoadLiveEnv(ctx, func(c *gotd.Config) {
		c.FloodWaitAbsorb = time.Nanosecond
		c.MaxConcurrentPiecesBot = 16
		c.MaxConcurrentPiecesUser = 16
		if conns > 0 {
			// The pool has max(reads, upload connections) connections.
			c.MaxConcurrentReads = conns
		}
		c.UploadConnections = conns
	})
	if err != nil {
		return nil, 0, nil, err
	}
	return env.Storage, env.Bot, env.Storage.Close, nil
}

// uploadConnections measures bot upload throughput per connection count and
// pieces in flight. Each connection count gets its own client, so its pool
// starts empty. Pieces are saved but never sent: nothing needs cleanup.
func (r *runner) uploadConnections(ctx context.Context, sec *section) error {
	size := int64(r.throughputMiB) * mib
	d := doc{r.seed + 900, size}
	sec.printf("Bot upload: %d MiB (%d pieces) per run of upload.saveBigFilePart, through the main connection "+
		"(0) or N connections of the home DC file pool, with P pieces in flight. Pieces are not sent.\n\n",
		r.throughputMiB, d.pieces())
	sec.printf("| connections | in flight | time | MiB/s | FLOOD_WAITs | result |\n|---|---|---|---|---|---|\n")
	main := r.s
	defer func() { r.s = main }()
	for _, conns := range r.uploadConns {
		s, bot, closeStorage, err := r.openUploadEnv(ctx, conns)
		if err != nil {
			return fmt.Errorf("open storage with %d upload connections: %w", conns, err)
		}
		r.s = s
		for _, inflight := range r.uploadInflight {
			r.mu.Lock()
			before := len(r.floods)
			r.mu.Unlock()
			t0 := time.Now()
			err = r.uploadPieces(ctx, bot, d, s.NewUploadID(), allPieces(d), inflight)
			took := time.Since(t0)
			r.mu.Lock()
			fw := len(r.floods) - before
			r.mu.Unlock()
			sec.printf("| %d | %d | %s | %.2f | %d | %s |\n", conns, inflight, took.Round(100*time.Millisecond), mibps(size, took), fw, errText(err))
			if err != nil {
				break
			}
		}
		r.s = main
		if closeErr := closeStorage(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("upload with %d connections: %w", conns, err)
		}
	}
	return nil
}
