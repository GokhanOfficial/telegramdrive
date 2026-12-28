package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

func correctnessServer(t *testing.T, database *db.DB) (*server, *fake.Storage) {
	t.Helper()
	storage := fake.New(fake.Options{})
	store := accounts.NewStore(database, nil)
	s := &server{db: database, config: &config.Config{}, accounts: store, router: accounts.NewRouter(store, nil),
		jobs: jobs.New(database, nil), storage: storage, activeParts: make(map[int64]int), uploadWork: make(chan struct{}, 3),
		inspectSlot: make(chan struct{}, 1)}
	s.archives.limits = config.ArchiveConfig{MaxEntries: 1000, MaxDiskBytes: 64 << 20, MaxMemoryBytes: 1 << 30, MaxTotalBytes: 64 << 20, MaxRatio: 200}
	now := time.Now().UTC()
	correctnessSQL(t, s, "INSERT INTO users (username,created_at) VALUES ('owner',?)", now)
	correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
	correctnessSQL(t, s, "INSERT INTO channels (telegram_id,owner_user_id,created_at) VALUES (100,1,?)", now)
	correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (1,1,TRUE)")
	correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES (?,'null',?), ('runtime.dedup-min-bytes','0',?)", encryptionSetting, now, now)
	return s, storage
}

func correctnessSQL(t *testing.T, s *server, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), s.db.Rebind(query), args...); err != nil {
		t.Fatal(err)
	}
}

func correctnessUpload(t *testing.T, s *server, name string, size int64) upload {
	t.Helper()
	u, _, _, err := s.beginUpload(t.Context(), 1, uploadRequest{name: name, size: size, mtime: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func correctnessPart(t *testing.T, s *server, u upload) uploadPart {
	t.Helper()
	parts, err := s.uploadParts(t.Context(), u.ID)
	if err != nil || len(parts) == 0 {
		t.Fatalf("load parts: %v", err)
	}
	return parts[0]
}

func TestDedupSkipsUnreachableMatchAndReturnsCopyHandle(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		content := []byte("the same bytes")
		h := contenthash.New()
		_, _ = h.Write(content)
		now := time.Now().UTC()
		correctnessSQL(t, s, "INSERT INTO channels (telegram_id,owner_user_id,active,created_at) VALUES (200,1,FALSE,?)", now)
		correctnessSQL(t, s, `INSERT INTO nodes (uid,user_id,name,kind,size,content_hash,created_at,modified_at)
			VALUES ('11111111111111111111111111111111',1,'old','file',?,?,?,?)`, len(content), contenthash.Hex(h.Sum()), now, now)
		correctnessSQL(t, s, `INSERT INTO file_parts (node_id,part_no,channel_id,message_id,plain_offset,plain_size,stored_size,part_hash)
			VALUES (1,1,2,1,0,?,?,'unused')`, len(content), len(content))
		source := correctnessUpload(t, s, "reachable", int64(len(content)))
		p := correctnessPart(t, s, source)
		if err := s.storeChunk(ctx, source, &p, 1, "owner", 0, source.Size, bytes.NewReader(content), func() {}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.finishUpload(ctx, source); err != nil {
			t.Fatal(err)
		}
		create := func(name string) int64 {
			t.Helper()
			storage.FailNext("CopyDocument", tg.FloodWait{Seconds: 1})
			req := httptest.NewRequest("POST", "/api/uploads", strings.NewReader(fmt.Sprintf(
				`{"parent_id":"0","name":%q,"size":%d,"segment_hashes":[%q]}`, name, len(content), contenthash.Hex(h.Segments()[0]))))
			w := httptest.NewRecorder()
			s.createUpload(w, req, user{ID: "1"}, "")
			var result struct {
				Status       string `json:"status"`
				ID           string `json:"upload_id"`
				Deduplicated bool   `json:"deduplicated"`
			}
			if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Status != "copy_pending" || !result.Deduplicated {
				t.Fatalf("expected pollable copy, got %d %s", w.Code, w.Body)
			}
			id, err := strconv.ParseInt(result.ID, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		poll := func(id int64, state string) {
			t.Helper()
			req := httptest.NewRequest("GET", "/api/uploads/"+strconv.FormatInt(id, 10), nil)
			req.SetPathValue("id", strconv.FormatInt(id, 10))
			w := httptest.NewRecorder()
			s.uploadStatus(w, req, user{ID: "1"}, "")
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"`+state+`"`) || !strings.Contains(w.Body.String(), `"deduplicated":true`) {
				t.Fatalf("poll %s: %d %s", state, w.Code, w.Body)
			}
		}
		run := func(id int64) {
			t.Helper()
			payload, _ := json.Marshal(copyPayload{id, 1})
			if err := s.runCopy(ctx, &jobs.Job{Payload: payload}); err != nil {
				t.Fatal(err)
			}
		}
		id := create("duplicate")
		poll(id, "uploading")
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL")
		run(id)
		run(id)
		poll(id, "completed")
		cancelled := create("cancelled")
		if err := s.abortUpload(ctx, 1, cancelled); err != nil {
			t.Fatal(err)
		}
		run(cancelled)
		if err := s.expireUploads(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.uploadByID(ctx, 1, cancelled); err == nil {
			t.Fatal("cancelled copy remained after cleanup")
		}
		if got := storage.Stats().Calls["CopyDocument"]; got != 3 {
			t.Fatalf("copy calls = %d, want 2 failed attempts and one successful copy", got)
		}
	})
}

func TestUploadLosesAssignedAccountAfterProgress(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		now := time.Now().UTC()
		correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
		correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (2,1,TRUE)")
		u := correctnessUpload(t, s, "partial", plainChunkSize+1)
		p := correctnessPart(t, s, u)
		if _, err := s.selectUploadRoute(ctx, u, &p); err != nil {
			t.Fatal(err)
		}
		first := make([]byte, plainChunkSize)
		if err := s.streamPieces(ctx, u, &p, 0, plainChunkSize, bytes.NewReader(first), func() {}); err != nil {
			t.Fatal(err)
		}
		oldAccount, oldFile := *p.Account, p.FileID
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = ? WHERE id = ?", now.Add(time.Hour), oldAccount)
		_, err := s.selectUploadRoute(ctx, u, &p)
		var paused accounts.ErrNoAccount
		if !errors.As(err, &paused) || paused.RetryAt.IsZero() || p.confirmed(u) != plainChunkSize {
			t.Fatalf("pause lost progress: part=%+v err=%v", p, err)
		}
		correctnessSQL(t, s, "UPDATE accounts SET enabled = FALSE WHERE id = ?", oldAccount)
		put := func(offset int64, payload []byte, code int, contains string) {
			t.Helper()
			r := httptest.NewRequest("PUT", fmt.Sprintf("/api/uploads/%d/parts/1?offset=%d", u.ID, offset), bytes.NewReader(payload))
			r.SetPathValue("id", strconv.FormatInt(u.ID, 10))
			r.SetPathValue("no", "1")
			w := httptest.NewRecorder()
			s.putChunk(w, r, user{ID: "1", Username: "owner"}, "")
			if w.Code != code || !strings.Contains(w.Body.String(), contains) {
				t.Fatalf("PUT %d: %d %s", offset, w.Code, w.Body)
			}
		}
		put(plainChunkSize, []byte{42}, 409, `"confirmed":0`)
		rerouted := correctnessPart(t, s, u)
		if rerouted.confirmed(u) != 0 || rerouted.FileID == oldFile || rerouted.Account == nil || *rerouted.Account == oldAccount ||
			!bytes.Equal(rerouted.PlainDigests, p.PlainDigests) {
			t.Fatalf("wrong reroute checkpoint: %+v", rerouted)
		}
		first[0] = 1
		put(0, first, 409, "segment_mismatch")
		first[0] = 0
		put(0, first, 200, "uploading")
		put(plainChunkSize, []byte{42}, 200, "completed")
		if got := storage.Stats().Calls["SendDocument"]; got != 1 {
			t.Fatalf("posted %d documents", got)
		}

		legacy := correctnessUpload(t, s, "legacy", 1)
		correctnessSQL(t, s, `UPDATE upload_parts SET account_id=?,channel_id=1,stored_size=?,pieces_total=?,pieces_confirmed=1
			WHERE upload_id=?`, oldAccount, int64(tg.BotMaxPieces+1)*tg.PieceSize, tg.BotMaxPieces+1, legacy.ID)
		r := httptest.NewRequest("GET", "/api/uploads/"+strconv.FormatInt(legacy.ID, 10), nil)
		r.SetPathValue("id", strconv.FormatInt(legacy.ID, 10))
		w := httptest.NewRecorder()
		s.uploadStatus(w, r, user{ID: "1"}, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), "upload_replan_required") {
			t.Fatalf("oversized legacy part: %d %s", w.Code, w.Body)
		}
		u = legacy
		put(0, []byte{1}, 409, "upload_replan_required")
	})
}

type scanFaultStorage struct {
	tg.Storage
	reads   []int
	readers []tg.AccountID
	failAt  int
}

func (s *scanFaultStorage) GetMessages(ctx context.Context, account tg.AccountID, channel int64, ids []int) ([]tg.Message, error) {
	s.reads = append(s.reads, ids[0])
	s.readers = append(s.readers, account)
	if len(s.reads) == s.failAt {
		return nil, tg.FloodWait{Seconds: 2}
	}
	return s.Storage.GetMessages(ctx, account, channel, ids)
}

func TestReconciliationResumesWithBotAfterFailedBatch(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		correctnessSQL(t, s, "INSERT INTO accounts (kind,is_premium,owner_user_id,created_at) VALUES ('user',TRUE,1,?)", time.Now().UTC())
		correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (2,1,TRUE)")
		u := correctnessUpload(t, s, "uncertain", 1)
		p := correctnessPart(t, s, u)
		correctnessSQL(t, s, `UPDATE upload_parts SET account_id=2,channel_id=1,pieces_confirmed=1,sending=TRUE,send_floor=0 WHERE upload_id=?`, u.ID)
		peer := tg.Peer{ChannelID: 100}
		text, err := s.encodeCaption(ctx, caption.Meta{Path: "/uncertain", User: "owner", ID: u.UID, Part: 1, Parts: 1, Size: 1, MTime: u.MTime.Unix(),
			PartHash: contenthash.Hex(contenthash.FromSegments(nil))})
		if err != nil {
			t.Fatal(err)
		}
		if err := storage.SavePiece(ctx, 2, p.FileID, 0, 1, []byte{1}); err != nil {
			t.Fatal(err)
		}
		message, err := storage.SendDocument(ctx, 2, peer, p.FileID, 1, "uncertain.p01", text)
		if err != nil {
			t.Fatal(err)
		}
		for range 250 {
			if _, err := storage.SendText(ctx, 1, peer, "later"); err != nil {
				t.Fatal(err)
			}
		}
		correctnessSQL(t, s, "UPDATE accounts SET paused_until=? WHERE id=2", time.Now().UTC().Add(time.Hour))
		fault := &scanFaultStorage{Storage: storage, failAt: 2}
		s.storage = fault
		payload, _ := json.Marshal(copyPayload{u.ID, 1})
		job := &jobs.Job{Payload: payload}
		var wait tg.FloodWait
		if err := s.finalizeReadyUpload(ctx, job); !errors.As(err, &wait) {
			t.Fatalf("expected second batch flood wait, got %v", err)
		}
		correctnessSQL(t, s, "UPDATE accounts SET paused_until = NULL WHERE id=1")
		correctnessSQL(t, s, "UPDATE accounts SET enabled = FALSE WHERE id=2")
		if err := s.finalizeReadyUpload(ctx, job); err != nil {
			t.Fatal(err)
		}
		part := correctnessPart(t, s, u)
		if part.Message == nil || *part.Message != int64(message.Ref.MessageID) || storage.Stats().Calls["SendDocument"] != 1 {
			t.Fatalf("did not recover the original post: %+v", part)
		}
		if fmt.Sprint(fault.reads) != "[251 151 151 51]" || fmt.Sprint(fault.readers) != "[1 1 1 1]" {
			t.Fatalf("scan reads %v using %v", fault.reads, fault.readers)
		}
		if n, err := s.completedNode(ctx, u); err != nil || n.Name != u.Name {
			t.Fatalf("upload not committed: %+v, %v", n, err)
		}
	})
}

func TestUnresolvedCancelledUploadDoesNotBlockCleanup(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		old := correctnessUpload(t, s, "old", 1)
		next := correctnessUpload(t, s, "next", 1)
		correctnessSQL(t, s, "UPDATE upload_parts SET sending = TRUE, channel_id=1, account_id=1 WHERE upload_id=?", old.ID)
		correctnessSQL(t, s, "UPDATE accounts SET enabled=FALSE")
		if err := s.abortUpload(t.Context(), 1, old.ID); err != nil {
			t.Fatal(err)
		}
		correctnessSQL(t, s, "UPDATE upload_sessions SET expires_at=? WHERE id=?", time.Now().UTC().Add(-time.Hour), next.ID)
		if err := s.expireUploads(t.Context(), nil); err == nil {
			t.Fatal("expected unresolved cleanup error")
		}
		if _, err := s.uploadByID(t.Context(), 1, old.ID); err != nil {
			t.Fatal("unresolved upload metadata must remain", err)
		}
		if _, err := s.uploadByID(t.Context(), 1, next.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("unresolved upload starved later cleanup", err)
		}
	})
}

func TestNewPremiumUploadsUseValidatedPartLimit(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		correctnessSQL(t, s, "UPDATE accounts SET kind='user',is_premium=TRUE")
		const maxStored = int64(tg.BotMaxPieces) * tg.PieceSize
		u := correctnessUpload(t, s, "large", maxStored+1)
		parts, err := s.uploadParts(t.Context(), u.ID)
		if err != nil || len(parts) != 2 || parts[0].Stored != maxStored || parts[1].Stored != 1 {
			t.Fatalf("new Premium upload must split at %d: %+v, %v", maxStored, parts, err)
		}
		legacy := correctnessUpload(t, s, "legacy-premium", 1)
		correctnessSQL(t, s, `UPDATE upload_parts SET stored_size=?,pieces_total=?,route_class=2
			WHERE upload_id=?`, maxStored+1, tg.BotMaxPieces+1, legacy.ID)
		p := correctnessPart(t, s, legacy)
		if _, err := s.selectUploadRoute(t.Context(), legacy, &p); err != nil || p.Account == nil || *p.Account != 1 {
			t.Fatalf("unassigned legacy Premium part cannot start: %+v, %v", p, err)
		}
		if _, err := s.selectUploadRoute(t.Context(), legacy, &p); err != nil {
			t.Fatalf("eligible legacy Premium part cannot resume: %v", err)
		}
	})
}

func TestChannelCapacityIncludesCopyAndConcurrentReservations(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		now := time.Now().UTC()
		correctnessSQL(t, s, "INSERT INTO channels (telegram_id,owner_user_id,created_at) VALUES (200,1,?)", now)
		correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (1,2,TRUE)")
		correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.channel-max-messages','2',?)", now)
		content := []byte{1}
		source := correctnessUpload(t, s, "source", 1)
		p := correctnessPart(t, s, source)
		if err := s.storeChunk(ctx, source, &p, 1, "owner", 0, 1, bytes.NewReader(content), func() {}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.finishUpload(ctx, source); err != nil {
			t.Fatal(err)
		}
		h := contenthash.New()
		_, _ = h.Write(content)
		digest := h.Segments()[0]
		copyReq := uploadRequest{name: "copy", size: 1, mtime: now, expected: digest[:]}
		queued, _, _, err := s.beginUpload(ctx, 1, copyReq)
		if err != nil || queued.CopySource == nil {
			t.Fatalf("copy not queued: %+v, %v", queued, err)
		}
		copyPart := correctnessPart(t, s, queued)
		if copyPart.Channel == nil || *copyPart.Channel != 2 {
			t.Fatalf("expected copy to use second channel: %+v", copyPart)
		}
		type placement struct {
			channel int64
			err     error
		}
		const competitors = 8
		results := make(chan placement, competitors)
		for i := range competitors {
			u := correctnessUpload(t, s, fmt.Sprintf("concurrent-%d", i), 1)
			p := correctnessPart(t, s, u)
			go func() {
				ch, err := s.selectUploadRoute(ctx, u, &p)
				results <- placement{ch, err}
			}()
		}
		count := map[int64]int{}
		for range competitors {
			r := <-results
			var unavailable accounts.ErrNoAccount
			if r.err == nil {
				count[r.channel]++
			} else if !errors.As(r.err, &unavailable) {
				t.Fatal(r.err)
			}
		}
		if count[100] != 1 || count[200] != 1 {
			t.Fatalf("expected one remaining slot per channel, got %v", count)
		}
		copyReq.name = "no-copy-capacity"
		fallback, _, _, err := s.beginUpload(ctx, 1, copyReq)
		if err != nil || fallback.CopySource != nil {
			t.Fatalf("dedup placed a copy in a full channel: %+v, %v", fallback, err)
		}
		if _, err := s.completeCopy(ctx, queued); err != nil {
			t.Fatal(err)
		}
		if got := storage.Stats().Calls["CopyDocument"]; got != 1 {
			t.Fatalf("reserved copy posted %d times", got)
		}
	})
}

func TestRolloverMaintainsTwoChannelsWithPremium(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		s.storage = fake.New(fake.Options{Self: map[tg.AccountID]tg.SelfInfo{2: {Premium: true}}})
		now := time.Now().UTC()
		correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.channel-max-messages','1',?)", now)
		countOpen := func(want int) {
			t.Helper()
			var n int
			err := database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM channels WHERE active=TRUE AND message_count<1").Scan(&n)
			if err != nil || n != want {
				t.Fatalf("open channels = %d, want %d: %v", n, want, err)
			}
		}
		if err := s.rolloverChannels(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		countOpen(1)
		correctnessSQL(t, s, "INSERT INTO accounts (kind,is_premium,owner_user_id,created_at) VALUES ('user',TRUE,1,?)", now)
		if err := s.rolloverChannels(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		countOpen(2)
		correctnessSQL(t, s, "UPDATE channels SET message_count=1 WHERE telegram_id=100")
		if err := s.rolloverChannels(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		countOpen(2)
	})
}

type blockedPieceStorage struct {
	tg.Storage
	entered chan struct{}
	release chan struct{}
}

func (s *blockedPieceStorage) SavePiece(ctx context.Context, account tg.AccountID, file int64, no, total int, data []byte) error {
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return s.Storage.SavePiece(ctx, account, file, no, total, data)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestPerAccountPartAdmission(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		ctx := t.Context()
		r := httptest.NewRequest("PATCH", "/api/admin/accounts/1", strings.NewReader(`{"max_concurrent_parts":1}`))
		r.SetPathValue("id", "1")
		w := httptest.NewRecorder()
		s.updateAccount(w, r, user{}, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"max_concurrent_parts":1`) {
			t.Fatalf("configure admission: %d %s", w.Code, w.Body)
		}
		fault := &blockedPieceStorage{Storage: storage, entered: make(chan struct{}, 2), release: make(chan struct{})}
		defer close(fault.release)
		s.storage = fault
		first := correctnessUpload(t, s, "one", 1)
		second := correctnessUpload(t, s, "two", 1)
		other := s
		if database.Dialect == db.Postgres {
			other = &server{db: database, config: s.config, accounts: s.accounts, router: s.router,
				jobs: s.jobs, storage: fault, activeParts: make(map[int64]int)}
		}
		start := func(s *server, u upload, p *uploadPart) error {
			return s.storeChunk(ctx, u, p, 1, "owner", 0, 1, bytes.NewReader([]byte{1}), func() {})
		}
		p1, p2 := correctnessPart(t, s, first), correctnessPart(t, s, second)
		// Verify an already assigned part also needs a new admission slot.
		if _, err := s.selectUploadRoute(ctx, second, &p2); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- start(s, first, &p1) }()
		select {
		case <-fault.entered:
		case err := <-done:
			t.Fatalf("first upload never started: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("first upload never started")
		}
		rejected := make(chan error, 1)
		go func() { rejected <- start(other, second, &p2) }()
		select {
		case err := <-rejected:
			var busy accounts.ErrNoAccount
			if !errors.As(err, &busy) || busy.RetryAt.IsZero() {
				t.Fatalf("second upload should wait for account admission: %v", err)
			}
		case <-fault.entered:
			t.Fatal("two concurrent parts entered the one-slot account")
		case <-time.After(5 * time.Second):
			t.Fatal("second upload did not return a retry response")
		}
		fault.release <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		go func() { done <- start(other, second, &p2) }()
		select {
		case <-fault.entered:
			fault.release <- struct{}{}
		case err := <-done:
			t.Fatalf("admission slot leaked: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("admission slot leaked")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

type uncertainCopyStorage struct {
	tg.Storage
}

func (s uncertainCopyStorage) CopyDocument(ctx context.Context, account tg.AccountID, src tg.MessageRef, dst tg.Peer, text string) (tg.Message, error) {
	_, err := s.Storage.CopyDocument(ctx, account, src, dst, text)
	if err != nil {
		return tg.Message{}, err
	}
	return tg.Message{}, tg.ErrOutcomeUnknown
}

func TestQueuedCopyReroutesAndReconcilesBeforeCancellation(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		ctx := t.Context()
		now := time.Now().UTC()
		correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
		correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (2,1,TRUE)")
		content := []byte{1}
		source := correctnessUpload(t, s, "copy-source", 1)
		p := correctnessPart(t, s, source)
		if err := s.storeChunk(ctx, source, &p, 1, "owner", 0, 1, bytes.NewReader(content), func() {}); err != nil {
			t.Fatal(err)
		}
		n, err := s.finishUpload(ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		h := contenthash.New()
		_, _ = h.Write(content)
		digest := h.Segments()[0]
		req := uploadRequest{name: "copy-retry", size: 1, mtime: now, expected: digest[:]}
		first, _, _, err := s.beginUpload(ctx, 1, req)
		if err != nil || first.CopySource == nil {
			t.Fatalf("copy not prepared: %+v, %v", first, err)
		}
		correctnessSQL(t, s, "UPDATE accounts SET enabled=FALSE WHERE id=1")
		s.storage = uncertainCopyStorage{storage}
		if _, err := s.completeCopy(ctx, first); !errors.Is(err, tg.ErrOutcomeUnknown) {
			t.Fatalf("copy should have rerouted then posted with uncertain outcome: %v", err)
		}
		part := correctnessPart(t, s, first)
		if part.Account == nil || *part.Account != 2 || !part.Sending {
			t.Fatalf("wrong copy route: %+v", part)
		}
		if copy, err := s.completeCopy(ctx, first); err != nil || copy.ID == n.ID {
			t.Fatalf("retry did not complete the existing copy: %+v %v", copy, err)
		}
		req.name = "copy-cancel"
		cancelled, _, _, err := s.beginUpload(ctx, 1, req)
		if err != nil || cancelled.CopySource == nil {
			t.Fatalf("copy not prepared: %+v, %v", cancelled, err)
		}
		if _, err := s.completeCopy(ctx, cancelled); !errors.Is(err, tg.ErrOutcomeUnknown) {
			t.Fatal(err)
		}
		if err := s.abortUpload(ctx, 1, cancelled.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.expireUploads(ctx, nil); err != nil {
			t.Fatal(err)
		}
		messages, err := storage.GetMessages(ctx, 2, 100, []int{1, 2, 3, 4, 5, 6})
		if err != nil || len(messages) != 2 || storage.Stats().Calls["CopyDocument"] != 2 {
			t.Fatalf("expected only source and completed copy: %v, %v", messages, err)
		}
	})
}

type concurrentCopyStorage struct {
	tg.Storage
	entered chan struct{}
	release chan struct{}
}

func (s concurrentCopyStorage) CopyDocument(ctx context.Context, account tg.AccountID, src tg.MessageRef, dst tg.Peer, text string) (tg.Message, error) {
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return s.Storage.CopyDocument(ctx, account, src, dst, text)
	case <-ctx.Done():
		return tg.Message{}, ctx.Err()
	}
}

func TestConcurrentCopyRequestsPostOnce(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, storage := correctnessServer(t, database)
		content := []byte{1}
		source := correctnessUpload(t, s, "shared-source", 1)
		p := correctnessPart(t, s, source)
		if err := s.storeChunk(ctx, source, &p, 1, "owner", 0, 1, bytes.NewReader(content), func() {}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.finishUpload(ctx, source); err != nil {
			t.Fatal(err)
		}
		h := contenthash.New()
		_, _ = h.Write(content)
		digest := h.Segments()[0]
		u, _, _, err := s.beginUpload(ctx, 1, uploadRequest{name: "shared-copy", size: 1, mtime: source.MTime, expected: digest[:]})
		if err != nil || u.CopySource == nil {
			t.Fatalf("copy not queued: %+v %v", u, err)
		}
		fault := concurrentCopyStorage{Storage: storage, entered: make(chan struct{}, 2), release: make(chan struct{})}
		s.storage = fault
		other := s
		if database.Dialect == db.Postgres {
			// Separate API processes share the PostgreSQL queue but have
			// different in-process locks and admission counters.
			other = &server{db: database, config: s.config, accounts: s.accounts, router: s.router,
				jobs: s.jobs, storage: fault, activeParts: make(map[int64]int)}
		}
		var copies sync.WaitGroup
		defer func() {
			close(fault.release)
			copies.Wait()
		}()
		type result struct {
			node *node
			err  error
		}
		results := make(chan result, 2)
		complete := func(server *server) {
			n, err := server.completeCopy(ctx, u)
			results <- result{n, err}
		}
		copies.Go(func() { complete(s) })
		select {
		case <-fault.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("first copy did not reach Telegram")
		}
		copies.Go(func() { complete(other) })
		select {
		case <-fault.entered:
			t.Fatal("concurrent request sent the same copy before resolving the first send")
		case r := <-results:
			t.Fatalf("concurrent request finished before original send: %+v", r)
		case <-time.After(250 * time.Millisecond):
		}
		fault.release <- struct{}{}
		first, second := <-results, <-results
		if first.err != nil || second.err != nil || first.node.ID != second.node.ID || storage.Stats().Calls["CopyDocument"] != 1 {
			t.Fatalf("concurrent copy results: %+v %+v", first, second)
		}
	})
}

func TestHealthRevocationRemovesAccountFromRouting(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		storage.FailNext("Self", tg.ErrAuthRevoked)
		if err := s.checkAccounts(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		list, err := s.accounts.List(t.Context())
		if err != nil || len(list) != 1 || list[0].Enabled || !strings.Contains(list[0].LastError, tg.ErrAuthRevoked.Error()) {
			t.Fatalf("revoked account remained selectable: %+v, %v", list, err)
		}
	})
}

func TestRejectedUploadChannelGrantCanReroute(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", time.Now().UTC())
		correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (2,1,TRUE)")
		u := correctnessUpload(t, s, "rejected-post", 1)
		put := func(p *uploadPart) error {
			return s.storeChunk(t.Context(), u, p, 1, "owner", 0, 1, bytes.NewReader([]byte{1}), func() {})
		}
		p := correctnessPart(t, s, u)
		storage.FailNext("SendDocument", tg.ErrForbidden)
		if err := put(&p); !errors.Is(err, tg.ErrForbidden) {
			t.Fatalf("expected initial send rejection: %v", err)
		}
		initial := *p.Account
		p = correctnessPart(t, s, u)
		if err := put(&p); err != nil || *p.Account == initial || p.Message == nil {
			t.Fatalf("failed to reroute after channel permission loss: %+v, %v", p, err)
		}
	})
}

func TestPendingUploadKeepsPauseUntilReaderAvailable(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		u := correctnessUpload(t, s, "paused-post", 1)
		correctnessSQL(t, s, "UPDATE upload_parts SET sending=TRUE,send_floor=0,channel_id=1,account_id=1,pieces_confirmed=1 WHERE upload_id=?", u.ID)
		pauseUntil := time.Now().UTC().Add(time.Hour)
		correctnessSQL(t, s, "UPDATE accounts SET paused_until=? WHERE id=1", pauseUntil)
		p := correctnessPart(t, s, u)
		_, err := s.selectUploadRoute(t.Context(), u, &p)
		var unavailable accounts.ErrNoAccount
		if !errors.As(err, &unavailable) || unavailable.RetryAt.Sub(pauseUntil).Abs() > time.Millisecond {
			t.Fatalf("expected retry when the channel reader returns: %v", err)
		}
		if !p.Sending || p.ConfirmedPieces != 1 || storage.Stats().Calls["SendDocument"] != 0 {
			t.Fatalf("pending post changed while paused: %+v", p)
		}
	})
}

func TestConcurrentRequestsForSameUploadPartAcrossServers(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		s, storage := correctnessServer(t, database)
		u := correctnessUpload(t, s, "one-part", 1)
		fault := &blockedPieceStorage{Storage: storage, entered: make(chan struct{}, 2), release: make(chan struct{})}
		s.storage = fault
		other := s
		if database.Dialect == db.Postgres {
			other = &server{db: database, config: s.config, accounts: s.accounts, router: s.router,
				jobs: s.jobs, storage: fault, activeParts: make(map[int64]int), uploadWork: make(chan struct{}, 3)}
		}
		call := func(s *server) *httptest.ResponseRecorder {
			path := "/api/uploads/" + strconv.FormatInt(u.ID, 10)
			req := httptest.NewRequest("PUT", path+"/parts/1?offset=0", bytes.NewReader([]byte{1})).WithContext(ctx)
			req.SetPathValue("id", strconv.FormatInt(u.ID, 10))
			req.SetPathValue("no", "1")
			w := httptest.NewRecorder()
			s.putChunk(w, req, user{ID: "1", Username: "owner"}, "")
			return w
		}
		var requests sync.WaitGroup
		defer func() {
			close(fault.release)
			requests.Wait()
		}()
		first := make(chan *httptest.ResponseRecorder, 1)
		requests.Go(func() { first <- call(s) })
		select {
		case <-fault.entered:
		case <-ctx.Done():
			t.Fatal("first request never reached Telegram")
		}
		second := make(chan *httptest.ResponseRecorder, 1)
		requests.Go(func() { second <- call(other) })
		select {
		case <-fault.entered:
			t.Fatal("another server entered the same part's upload concurrently")
		case w := <-second:
			if w.Code != 429 || !strings.Contains(w.Body.String(), "upload_busy") {
				t.Fatalf("concurrent PUT: %d %s", w.Code, w.Body)
			}
		case <-ctx.Done():
			t.Fatal("concurrent PUT did not return")
		}
		fault.release <- struct{}{}
		if w := <-first; w.Code != 200 || !strings.Contains(w.Body.String(), "completed") {
			t.Fatalf("original PUT: %d %s", w.Code, w.Body)
		}
	})
}

func TestCopyPlacementFindsCapacityForRestrictedSourcePart(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		now := time.Now().UTC()
		correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
		correctnessSQL(t, s, `INSERT INTO channels (telegram_id,owner_user_id,active,created_at)
			VALUES (200,1,TRUE,?), (300,1,FALSE,?), (400,1,FALSE,?)`, now, now, now)
		correctnessSQL(t, s, `INSERT INTO account_channels (account_id,channel_id,is_admin)
			VALUES (1,3,TRUE), (1,4,TRUE), (2,2,TRUE), (2,3,TRUE)`)
		correctnessSQL(t, s, `INSERT INTO nodes (uid,user_id,name,kind,size,created_at,modified_at)
			VALUES ('11111111111111111111111111111111',1,'source-multipart','file',?,?,?)`, contenthash.SegmentSize+1, now, now)
		correctnessSQL(t, s, `INSERT INTO file_parts (node_id,part_no,channel_id,message_id,plain_offset,plain_size,stored_size,part_hash)
			VALUES (1,1,3,1,0,?,?,'unused'), (1,2,4,1,?,1,1,'unused')`, contenthash.SegmentSize, contenthash.SegmentSize, contenthash.SegmentSize)
		ctx := t.Context()
		err := database.InTx(ctx, func(tx *sql.Tx) error {
			routes, err := s.copyRoutes(ctx, tx, 1, 1, 1, 0, nil, false)
			if err != nil {
				return err
			}
			if len(routes) != 2 || routes[0].channel != 2 || routes[1].channel != 1 {
				return fmt.Errorf("could not allocate feasible routes: %+v", routes)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestPollReportsExhaustedCopyJob(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		u := correctnessUpload(t, s, "failed-copy", 1)
		correctnessSQL(t, s, "UPDATE upload_sessions SET copy_source_id=42 WHERE id=?", u.ID)
		now := time.Now().UTC()
		id := strconv.FormatInt(u.ID, 10)
		correctnessSQL(t, s, `INSERT INTO jobs (kind,state,run_at,dedupe_key,created_at,last_error) VALUES
			('copy_file','dead',?,?,?,'internal failure')`, now, copyJob+":"+id, now)
		req := httptest.NewRequest("GET", "/api/uploads/"+id, nil)
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.uploadStatus(w, req, user{ID: "1"}, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"error_code":"copy_failed"`) ||
			strings.Contains(w.Body.String(), "internal failure") {
			t.Fatalf("exhausted copy job status: %d %s", w.Code, w.Body)
		}
	})
}

func TestCopyReroutesAfterTelegramRejectsGrant(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, storage := correctnessServer(t, database)
		ctx := t.Context()
		now := time.Now().UTC()
		correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
		correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (2,1,TRUE)")
		source := correctnessUpload(t, s, "copy-source", 1)
		p := correctnessPart(t, s, source)
		if err := s.storeChunk(ctx, source, &p, 1, "owner", 0, 1, bytes.NewReader([]byte{1}), func() {}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.finishUpload(ctx, source); err != nil {
			t.Fatal(err)
		}
		h := contenthash.New()
		_, _ = h.Write([]byte{1})
		digest := h.Segments()[0]
		copy, _, _, err := s.beginUpload(ctx, 1, uploadRequest{
			name: "copy-retry", size: 1, mtime: now, expected: digest[:],
		})
		if err != nil || copy.CopySource == nil {
			t.Fatalf("copy not prepared: %+v, %v", copy, err)
		}
		storage.FailNext("CopyDocument", tg.ErrForbidden)
		if _, err := s.completeCopy(ctx, copy); !errors.Is(err, tg.ErrForbidden) {
			t.Fatalf("expected Telegram permission rejection: %v", err)
		}
		n, err := s.completeCopy(ctx, copy)
		p = correctnessPart(t, s, copy)
		if err != nil || n == nil || p.Account == nil || *p.Account != 2 {
			t.Fatalf("copy did not complete using the remaining grant: %+v, %+v, %v", n, p, err)
		}
	})
}

func TestUnresolvedPartDoesNotBlockCleanupOfLaterParts(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		u := correctnessUpload(t, s, "multipart-cancel", 1)
		correctnessSQL(t, s, "UPDATE upload_parts SET sending=TRUE, channel_id=1, account_id=1 WHERE upload_id=?", u.ID)
		correctnessSQL(t, s, `INSERT INTO upload_parts
			(upload_id,part_no,tg_file_id,pieces_total,plain_offset,plain_size,stored_size)
			VALUES (?,2,234,1,1,1,1)`, u.ID)
		correctnessSQL(t, s, "UPDATE accounts SET enabled=FALSE")
		if err := s.abortUpload(t.Context(), 1, u.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.expireUploads(t.Context(), nil); !errors.Is(err, tg.ErrOutcomeUnknown) {
			t.Fatalf("expected unresolved cleanup error: %v", err)
		}
		parts, err := s.uploadParts(t.Context(), u.ID)
		if err != nil || len(parts) != 1 || parts[0].No != 1 {
			t.Fatalf("expected only the unresolved part to remain: %+v, %v", parts, err)
		}
	})
}

func TestProtocolRetryDoesNotCancelLivePostgresStream(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		if database.Dialect != db.Postgres {
			return
		}
		s, storage := correctnessServer(t, database)
		s.streamOwner = "protocol:first"
		fault := &blockedPieceStorage{Storage: storage, entered: make(chan struct{}, 1), release: make(chan struct{})}
		var stream sync.WaitGroup
		defer func() {
			close(fault.release)
			stream.Wait()
		}()
		s.storage = fault
		d := protocolDrive{s: s, owner: 1, username: "owner"}
		req := uploadRequest{path: []string{"live"}, size: 1, mtime: time.Now().UTC(), overwrite: true}
		done := make(chan error, 1)
		stream.Go(func() {
			_, err := d.put(t.Context(), req, bytes.NewReader([]byte{1}), func() {})
			done <- err
		})
		select {
		case <-fault.entered:
		case err := <-done:
			t.Fatalf("first stream ended before it sent a piece: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("first stream did not send a piece")
		}
		req.streamOwner = "protocol:second"
		_, _, _, err := s.beginUpload(t.Context(), 1, req)
		if !errors.Is(err, errNameConflict) {
			t.Fatalf("second server must preserve the live stream's destination reservation: %v", err)
		}
		fault.release <- struct{}{}
		if err := <-done; err != nil {
			t.Fatalf("first stream could not publish: %v", err)
		}
	})
}
