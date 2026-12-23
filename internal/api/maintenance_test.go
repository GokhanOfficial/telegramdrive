package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

type maintenanceCall struct {
	op      string
	account tg.AccountID
	channel int64
}

// faultyChannels fails calls by account and channel, unlike fake.FailNext,
// which fails whatever comes next, and records who called which channel.
type faultyChannels struct {
	tg.Storage
	mu    sync.Mutex
	fault func(account tg.AccountID, channel int64) error
	calls []maintenanceCall
}

func (s *faultyChannels) call(op string, account tg.AccountID, channel int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, maintenanceCall{op, account, channel})
	if s.fault == nil {
		return nil
	}
	return s.fault(account, channel)
}

func (s *faultyChannels) setFault(fault func(tg.AccountID, int64) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fault, s.calls = fault, nil
}

func (s *faultyChannels) count(match func(maintenanceCall) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(s.calls), func(c maintenanceCall) bool { return !match(c) }))
}

func (s *faultyChannels) channelCalls(channel int64) int {
	return s.count(func(c maintenanceCall) bool { return c.channel == channel })
}

func (s *faultyChannels) accountCalls(account tg.AccountID) int {
	return s.count(func(c maintenanceCall) bool { return c.account == account })
}

func (s *faultyChannels) EditCaption(ctx context.Context, account tg.AccountID, ref tg.MessageRef, text string) error {
	if err := s.call("EditCaption", account, ref.Channel); err != nil {
		return err
	}
	return s.Storage.EditCaption(ctx, account, ref, text)
}

func (s *faultyChannels) DeleteMessages(ctx context.Context, account tg.AccountID, channel int64, ids []int) error {
	if err := s.call("DeleteMessages", account, channel); err != nil {
		return err
	}
	return s.Storage.DeleteMessages(ctx, account, channel, ids)
}

func (s *faultyChannels) SendText(ctx context.Context, account tg.AccountID, peer tg.Peer, text string) (tg.Message, error) {
	if err := s.call("SendText", account, peer.ChannelID); err != nil {
		return tg.Message{}, err
	}
	return s.Storage.SendText(ctx, account, peer, text)
}

func (s *faultyChannels) CreateChannel(ctx context.Context, account tg.AccountID, title, about string) (tg.Peer, error) {
	if err := s.call("CreateChannel", account, 0); err != nil {
		return tg.Peer{}, err
	}
	return s.Storage.CreateChannel(ctx, account, title, about)
}

func failChannels(err error, channels ...int64) func(tg.AccountID, int64) error {
	return func(_ tg.AccountID, channel int64) error {
		if slices.Contains(channels, channel) {
			return err
		}
		return nil
	}
}

// maintenanceDrive has two users. The first one's bot (account 1) serves the
// channels 100 and 101 (rows 1 and 2), the second one's bot (account 2)
// serves channel 200 (row 3).
type maintenanceDrive struct {
	*server
	t     *testing.T
	fault *faultyChannels
	fake  *fake.Storage
	files int
}

func newMaintenanceDrive(t *testing.T, database *db.DB) *maintenanceDrive {
	t.Helper()
	s, storage := correctnessServer(t, database)
	d := &maintenanceDrive{server: s, t: t, fake: storage, fault: &faultyChannels{Storage: storage}}
	s.storage = d.fault
	now := time.Now().UTC()
	correctnessSQL(t, s, "INSERT INTO users (username,created_at) VALUES ('other',?)", now)
	correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',2,?)", now)
	correctnessSQL(t, s, "INSERT INTO channels (telegram_id,owner_user_id,created_at) VALUES (101,1,?), (200,2,?)", now, now)
	correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (1,2,TRUE), (2,3,TRUE)")
	return d
}

func (d *maintenanceDrive) node(owner int64, parent *int64, kind string) int64 {
	d.t.Helper()
	d.files++
	var id int64
	now := time.Now().UTC()
	name := fmt.Sprintf("%s-%03d", kind, d.files)
	if err := d.db.QueryRowContext(d.t.Context(), d.db.Rebind(`INSERT INTO nodes (uid,user_id,parent_id,name,name_fold,kind,size,created_at,modified_at)
		VALUES (?,?,?,?,?,?,?,?,?) RETURNING id`), fmt.Sprintf("%032x", d.files), owner, parent, name, name, kind, 5, now, now).Scan(&id); err != nil {
		d.t.Fatal(err)
	}
	return id
}

// file stores a file with one part in each of the given channels and an
// out-of-date caption.
func (d *maintenanceDrive) file(owner int64, parent *int64, channels ...int64) int64 {
	d.t.Helper()
	id := d.node(owner, parent, "file")
	correctnessSQL(d.t, d.server, "UPDATE nodes SET caption_rev = 1 WHERE id = ?", id)
	for i, channel := range channels {
		msg, err := d.fake.SendText(d.t.Context(), 1, tg.Peer{ChannelID: channel}, "old caption")
		if err != nil {
			d.t.Fatal(err)
		}
		correctnessSQL(d.t, d.server, `INSERT INTO file_parts (node_id,part_no,channel_id,message_id,plain_offset,plain_size,stored_size,part_hash)
			SELECT ?,?,id,?,?,1,1,? FROM channels WHERE telegram_id = ?`, id, i+1, msg.Ref.MessageID, i, strings.Repeat("a", 64), channel)
	}
	return id
}

func (d *maintenanceDrive) refs(node int64) []tg.MessageRef {
	d.t.Helper()
	rows, err := d.db.QueryContext(d.t.Context(), d.db.Rebind(`SELECT c.telegram_id, p.message_id FROM file_parts p
		JOIN channels c ON c.id = p.channel_id WHERE p.node_id = ? ORDER BY p.part_no`), node)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var refs []tg.MessageRef
	for rows.Next() {
		var ref tg.MessageRef
		if err := rows.Scan(&ref.Channel, &ref.MessageID); err != nil {
			d.t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return refs
}

func (d *maintenanceDrive) exists(ref tg.MessageRef) bool {
	d.t.Helper()
	messages, err := d.fake.GetMessages(d.t.Context(), 1, ref.Channel, []int{ref.MessageID})
	if err != nil {
		d.t.Fatal(err)
	}
	return len(messages) == 1
}

func (d *maintenanceDrive) queryInt(query string, args ...any) int {
	d.t.Helper()
	var n int
	if err := d.db.QueryRowContext(d.t.Context(), d.db.Rebind(query), args...).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

// synced reports whether the file's caption is recorded as applied.
func (d *maintenanceDrive) synced(node int64) bool {
	d.t.Helper()
	return d.queryInt(`SELECT COUNT(*) FROM file_parts p JOIN nodes n ON n.id = p.node_id
		WHERE n.id = ? AND p.caption_rev_applied < n.caption_rev`, node) == 0
}

// captioned reports whether Telegram has the file's current caption.
func (d *maintenanceDrive) captioned(node int64) bool {
	d.t.Helper()
	ref := d.refs(node)[0]
	messages, err := d.fake.GetMessages(d.t.Context(), 1, ref.Channel, []int{ref.MessageID})
	if err != nil || len(messages) != 1 {
		d.t.Fatalf("read %+v: %d messages, %v", ref, len(messages), err)
	}
	_, err = caption.Parse(messages[0].Text, nil)
	return err == nil
}

func (d *maintenanceDrive) trash(root int64) {
	d.t.Helper()
	correctnessSQL(d.t, d.server, subtree+`UPDATE nodes SET trashed_at = ?, trash_root_id = ?, purging = (id = ?)
		WHERE id IN (SELECT id FROM subtree)`, root, d.owner(root), d.owner(root), time.Now().UTC(), root, root)
}

func (d *maintenanceDrive) owner(node int64) int64 {
	return int64(d.queryInt("SELECT user_id FROM nodes WHERE id = ?", node))
}

func (d *maintenanceDrive) stored(node int64) bool {
	return d.queryInt("SELECT COUNT(*) FROM nodes WHERE id = ?", node) == 1
}

func (d *maintenanceDrive) heal() {
	d.fault.setFault(nil)
	correctnessSQL(d.t, d.server, "UPDATE accounts SET paused_until = NULL, enabled = TRUE")
}

func wantPause(t *testing.T, err error, seconds int) {
	t.Helper()
	var after jobs.RetryAfter
	var flood tg.FloodWait
	if !errors.As(err, &after) && errors.As(err, &flood) {
		after.At = time.Now().Add(flood.RetryDelay())
	}
	if wait := time.Until(after.At); wait > time.Duration(seconds)*time.Second || wait < time.Duration(seconds-30)*time.Second {
		t.Fatalf("run = %v, want a retry in about %d seconds", err, seconds)
	}
}

func TestCaptionSyncPassesDeletedMessage(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := newMaintenanceDrive(t, database)
		gone := d.file(1, nil, 100)
		same, other := d.file(1, nil, 100), d.file(2, nil, 200)
		ref := d.refs(gone)[0]
		if err := d.fake.DeleteMessages(ctx, 1, ref.Channel, []int{ref.MessageID}); err != nil {
			t.Fatal(err)
		}
		if err := d.syncCaptions(ctx, nil); err != nil {
			t.Fatalf("a deleted message failed the run: %v", err)
		}
		if !d.captioned(same) || !d.captioned(other) || !d.synced(gone) {
			t.Fatalf("captions: same channel %t, other user %t, deleted settled %t", d.captioned(same), d.captioned(other), d.synced(gone))
		}
		d.fault.setFault(nil)
		if err := d.syncCaptions(ctx, nil); err != nil || d.fault.channelCalls(100) != 0 {
			t.Fatalf("deleted message was called again: %d calls, %v", d.fault.channelCalls(100), err)
		}
	})
}

func TestCaptionSyncContinuesPastBrokenChannel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		calls  int  // to the broken channel, which has 12 outdated parts
		shared bool // the account still serves its other channel
	}{
		{"forbidden", tg.ErrForbidden, 1, true},
		{"flood", tg.FloodWait{Seconds: 3600}, 1, false},
		{"revoked", tg.ErrAuthRevoked, 1, false},
		{"transient", errors.New("rpc timeout"), 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				d := newMaintenanceDrive(t, database)
				var broken []int64
				for range 12 {
					broken = append(broken, d.file(1, nil, 100))
				}
				same, other := d.file(1, nil, 101), d.file(2, nil, 200)
				d.fault.setFault(failChannels(tc.err, 100))
				err := d.syncCaptions(ctx, nil)
				if tc.name == "flood" {
					wantPause(t, err, 3600)
				} else if !errors.Is(err, tc.err) {
					t.Fatalf("run = %v, want %v", err, tc.err)
				}
				if !d.captioned(other) || d.captioned(same) != tc.shared {
					t.Fatalf("captions: other user %t, same user %t (want %t)", d.captioned(other), d.captioned(same), tc.shared)
				}
				if got := d.fault.channelCalls(100); got != tc.calls {
					t.Fatalf("%d calls to the broken channel, want %d", got, tc.calls)
				}
				for _, id := range broken {
					if d.synced(id) {
						t.Fatal("a caption that was not edited is marked applied")
					}
				}
				if tc.name == "flood" {
					before := d.fault.accountCalls(1)
					wantPause(t, d.syncCaptions(ctx, nil), 3600)
					if got := d.fault.accountCalls(1); got != before {
						t.Fatal("paused account was called before its pause ended")
					}
				}
				d.heal()
				if err := d.syncCaptions(ctx, nil); err != nil {
					t.Fatal(err)
				}
				for _, id := range append(broken, same) {
					if !d.captioned(id) || !d.synced(id) {
						t.Fatal("captions of the recovered channel are still outdated")
					}
				}
			})
		})
	}
}

// The outcome must not depend on which of the channel's accounts answers last.
func TestCaptionSyncWithDisagreeingAccounts(t *testing.T) {
	flood := tg.FloodWait{Seconds: 3600}
	for _, tc := range []struct {
		name          string
		first, second error // of accounts 1 and 3
		settled       bool
	}{
		{"missing then forbidden", nil, tg.ErrForbidden, true},
		{"forbidden then missing", tg.ErrForbidden, nil, true},
		{"missing then flood", nil, flood, false},
		{"flood then missing", flood, nil, false},
		{"missing then transient", nil, errors.New("rpc timeout"), false},
		{"transient then missing", errors.New("rpc timeout"), nil, false},
		{"missing then revoked", nil, tg.ErrAuthRevoked, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				d := newMaintenanceDrive(t, database)
				correctnessSQL(t, d.server, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", time.Now().UTC())
				correctnessSQL(t, d.server, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (3,1,TRUE)")
				gone, healthy := d.file(1, nil, 100), d.file(1, nil, 100)
				ref := d.refs(gone)[0]
				if err := d.fake.DeleteMessages(ctx, 1, ref.Channel, []int{ref.MessageID}); err != nil {
					t.Fatal(err)
				}
				d.fault.setFault(func(account tg.AccountID, _ int64) error {
					if account == 1 {
						return tc.first
					}
					return tc.second
				})
				err := d.syncCaptions(ctx, nil)
				if (err == nil) != tc.settled || d.synced(gone) != tc.settled {
					t.Fatalf("run = %v, deleted part settled = %t, want %t", err, d.synced(gone), tc.settled)
				}
				if !d.captioned(healthy) {
					t.Fatal("the working account did not edit the channel's other file")
				}
				if tc.settled {
					return
				}
				d.fault.setFault(nil) // a paused or revoked account stays out of the way
				if err := d.syncCaptions(ctx, nil); err != nil || !d.synced(gone) {
					t.Fatalf("deleted part never settled: %v", err)
				}
			})
		})
	}
}

func TestPurgeContinuesPastBrokenChannel(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"forbidden", tg.ErrForbidden}, {"flood", tg.FloodWait{Seconds: 3600}}} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				d := newMaintenanceDrive(t, database)
				first, second := d.file(1, nil, 100), d.file(1, nil, 100)
				other := d.file(2, nil, 200)
				refs := []tg.MessageRef{d.refs(first)[0], d.refs(second)[0], d.refs(other)[0]}
				for _, id := range []int64{first, second, other} {
					d.trash(id)
				}
				d.fault.setFault(failChannels(tc.err, 100))
				err := d.purgeTrash(ctx, nil)
				if tc.name == "flood" {
					wantPause(t, err, 3600)
				} else if !errors.Is(err, tc.err) {
					t.Fatalf("run = %v, want %v", err, tc.err)
				}
				if d.stored(other) || d.exists(refs[2]) {
					t.Fatal("the other user's trash was not emptied")
				}
				if len(d.refs(first)) != 1 || len(d.refs(second)) != 1 || !d.exists(refs[0]) || !d.exists(refs[1]) {
					t.Fatal("metadata of undeleted messages was dropped")
				}
				if got := d.fault.channelCalls(100); got != 1 {
					t.Fatalf("%d calls to the broken channel, want 1", got)
				}
				d.heal()
				if err := d.purgeTrash(ctx, nil); err != nil || d.stored(first) || d.stored(second) || d.exists(refs[0]) || d.exists(refs[1]) {
					t.Fatalf("purge did not finish after the channel recovered: %v", err)
				}
			})
		})
	}
}

func TestPurgeAcrossGoodAndBrokenChannel(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := newMaintenanceDrive(t, database)
		root := d.node(1, nil, "dir")
		split := d.file(1, &root, 101, 100, 101)
		good := d.file(1, &root, 101)
		splitRefs, goodRefs := d.refs(split), d.refs(good)
		d.trash(root)
		d.fault.setFault(failChannels(tg.ErrForbidden, 100))
		for run := range 2 {
			if err := d.purgeTrash(ctx, nil); !errors.Is(err, tg.ErrForbidden) {
				t.Fatalf("run %d = %v, want forbidden", run, err)
			}
			// Exactly the part in the broken channel is left, and it can
			// still be reached from the root.
			if left := d.refs(split); len(left) != 1 || left[0] != splitRefs[1] || !d.exists(left[0]) {
				t.Fatalf("run %d left parts %v, want only %v", run, left, splitRefs[1])
			}
			if !d.stored(root) || !d.stored(split) || len(d.refs(good)) != 0 ||
				d.exists(splitRefs[0]) || d.exists(splitRefs[2]) || d.exists(goodRefs[0]) {
				t.Fatalf("run %d left an inconsistent root", run)
			}
		}
		if got := d.fault.channelCalls(101); got != 1 {
			t.Fatalf("%d calls to the good channel in two runs, want 1", got)
		}
		d.heal()
		if err := d.purgeTrash(ctx, nil); err != nil || d.stored(root) || d.stored(split) || d.stored(good) || d.exists(splitRefs[1]) {
			t.Fatalf("purge did not finish after the channel recovered: %v", err)
		}
	})
}

func TestPurgePassesFileBeingCopied(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := newMaintenanceDrive(t, database)
		source, other := d.file(1, nil, 100), d.file(2, nil, 200)
		now := time.Now().UTC()
		correctnessSQL(t, d.server, `INSERT INTO upload_sessions (uid,user_id,name,size,state,created_at,updated_at,expires_at,copy_source_id)
			VALUES (?,1,'copy',5,'uploading',?,?,?,?)`, strings.Repeat("b", 32), now, now, now.Add(time.Hour), source)
		d.trash(source)
		d.trash(other)
		wantPause(t, d.purgeTrash(ctx, nil), 60)
		if d.stored(other) {
			t.Fatal("a pending copy held up another user's trash")
		}
		if !d.stored(source) || d.fault.channelCalls(100) != 0 {
			t.Fatal("the source of a pending copy was purged")
		}
	})
}

func TestVaultPublishContinuesPastBrokenChannel(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"forbidden", tg.ErrForbidden}, {"flood", tg.FloodWait{Seconds: 3600}}} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				d := newMaintenanceDrive(t, database)
				correctnessSQL(t, d.server, `UPDATE settings SET value_json = '"#tgdvault1 test"' WHERE key = ?`, encryptionSetting)
				d.fault.setFault(failChannels(tc.err, 100))
				err := d.publishVaults(ctx, nil)
				if tc.name == "flood" {
					wantPause(t, err, 3600)
				} else if !errors.Is(err, tc.err) {
					t.Fatalf("run = %v, want %v", err, tc.err)
				}
				published := func(channel int64) bool {
					return d.queryInt("SELECT COUNT(*) FROM channels WHERE telegram_id = ? AND is_vault_published = TRUE", channel) == 1
				}
				if !published(200) || d.fake.Pinned(200) == 0 || published(100) {
					t.Fatalf("published: healthy %t, broken %t", published(200), published(100))
				}
				if got := d.fault.channelCalls(100); got != 1 {
					t.Fatalf("%d calls to the broken channel, want 1", got)
				}
				// The flooded bot must not go on to its next channel.
				if flooded := tc.name == "flood"; published(101) == flooded {
					t.Fatalf("published the account's second channel = %t", published(101))
				}
				d.heal()
				if err := d.publishVaults(ctx, nil); err != nil || !published(100) || !published(101) {
					t.Fatalf("vaults not published after recovery: %v", err)
				}
			})
		})
	}
}

func TestExpiredUploadsCallBrokenChannelOnce(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := newMaintenanceDrive(t, database)
		now := time.Now().UTC()
		for i, channel := range []int64{1, 1, 3} {
			owner := 1 + channel/3
			correctnessSQL(t, d.server, `INSERT INTO upload_sessions (uid,user_id,name,size,state,created_at,updated_at,expires_at)
				VALUES (?,?,?,2,'cancelled',?,?,?)`, fmt.Sprintf("%032x", i+1), owner, fmt.Sprint(i), now, now, now)
			for part := range 2 {
				correctnessSQL(t, d.server, `INSERT INTO upload_parts (upload_id,part_no,tg_file_id,pieces_total,plain_offset,plain_size,stored_size,channel_id,message_id)
					VALUES (?,?,?,1,?,1,1,?,?)`, i+1, part+1, 10*i+part, part, channel, 10*i+part+1)
			}
		}
		d.fault.setFault(failChannels(tg.ErrForbidden, 100))
		if err := d.expireUploads(ctx, nil); !errors.Is(err, tg.ErrForbidden) {
			t.Fatalf("run = %v, want forbidden", err)
		}
		if got := d.fault.channelCalls(100); got != 1 {
			t.Fatalf("%d calls to the broken channel, want 1", got)
		}
		if left := d.queryInt("SELECT COUNT(*) FROM upload_parts WHERE channel_id = 1"); left != 4 {
			t.Fatalf("%d undeleted posts still recorded, want 4", left)
		}
		if left := d.queryInt("SELECT COUNT(*) FROM upload_sessions WHERE user_id = 2"); left != 0 {
			t.Fatal("the other user's cancelled upload was not cleaned up")
		}
	})
}

// A job waiting out one user's flood pause must not absorb another user's
// change, and running it early must not call the paused account.
func TestChangeDuringFloodPauseSyncsPromptly(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		d := newMaintenanceDrive(t, database)
		d.file(1, nil, 100)
		other := d.file(2, nil, 200)
		correctnessSQL(t, d.server, "UPDATE nodes SET caption_rev = 0 WHERE id = ?", other)
		d.fault.setFault(failChannels(tg.FloodWait{Seconds: 3600}, 100))
		enqueue := func() {
			if _, err := d.jobs.Enqueue(t.Context(), captionJob, nil, jobs.Dedupe(captionJob)); err != nil {
				t.Error(err)
			}
		}
		enqueue()
		ctx, cancel := context.WithCancel(t.Context())
		var worker sync.WaitGroup
		worker.Go(func() {
			jobs.Run(ctx, d.jobs, map[string]jobs.Handler{captionJob: d.syncCaptions}, jobs.WorkerOpts{PollInterval: 5 * time.Millisecond})
		})
		defer worker.Wait()
		defer cancel()
		waiting := func() bool {
			return d.queryInt("SELECT COUNT(*) FROM jobs WHERE state = 'pending' AND run_at > ?", time.Now().UTC().Add(50*time.Minute)) == 1
		}
		eventually := func(what string, cond func() bool) {
			t.Helper()
			for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for %s", what)
				}
			}
		}
		eventually("the flood pause", waiting)
		correctnessSQL(t, d.server, "UPDATE nodes SET caption_rev = 1 WHERE id = ?", other)
		enqueue()
		eventually("the other user's caption", func() bool { return d.synced(other) })
		eventually("the job to wait for the pause again", waiting)
		if got := d.fault.accountCalls(1); got != 1 || !d.captioned(other) {
			t.Fatalf("flooded account called %d times, want 1; other caption edited = %t", got, d.captioned(other))
		}
	})
}

func TestRolloverPausesFloodedCreator(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := newMaintenanceDrive(t, database)
		d.fault.Storage = fake.New(fake.Options{Self: map[tg.AccountID]tg.SelfInfo{3: {Premium: true}, 4: {Premium: true}}})
		now := time.Now().UTC()
		correctnessSQL(t, d.server, "UPDATE channels SET active = FALSE WHERE telegram_id = 101")
		correctnessSQL(t, d.server, "INSERT INTO accounts (kind,is_premium,owner_user_id,created_at) VALUES ('user',TRUE,1,?), ('user',TRUE,2,?)", now, now)
		d.fault.setFault(func(account tg.AccountID, _ int64) error {
			if account == 3 {
				return tg.FloodWait{Seconds: 3600}
			}
			return nil
		})
		wantPause(t, d.rolloverChannels(ctx, nil), 3600)
		if got := d.queryInt("SELECT COUNT(*) FROM channels WHERE owner_user_id = 2 AND active = TRUE"); got != 2 {
			t.Fatalf("the other user has %d channels, want 2", got)
		}
		if err := d.rolloverChannels(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if got := d.fault.accountCalls(3); got != 1 {
			t.Fatalf("flooded creator called %d times, want 1", got)
		}
	})
}
