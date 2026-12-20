package api

import (
	"errors"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
)

func TestUploadConcurrencyFollowsAccountsUnlessPinned(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, _ := correctnessServer(t, database)
		s.uploadWork = make(chan struct{}, 8)
		limit := func() int64 {
			t.Helper()
			defs, err := s.settings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			n, err := s.uploadConcurrency(ctx, defs)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		// One bot admitting two parts: the automatic floor applies.
		if got := limit(); got != uploadAutoMinConcurrency {
			t.Fatalf("one bot: limit %d, want %d", got, uploadAutoMinConcurrency)
		}
		now := time.Now().UTC()
		for range 3 {
			correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
		}
		// A non-Premium user session never uploads and adds no slots.
		correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,max_concurrent_parts,created_at) VALUES ('user',1,8,?)", now)
		if got := limit(); got != 8 {
			t.Fatalf("four bots x two parts: limit %d, want 8", got)
		}
		s.uploadWork = make(chan struct{}, 6)
		if got := limit(); got != 6 {
			t.Fatalf("memory budget: limit %d, want 6", got)
		}
		correctnessSQL(t, s, "INSERT INTO settings (key,value_json,updated_at) VALUES ('runtime.upload-concurrency','2',?)", now)
		if got := limit(); got != 2 {
			t.Fatalf("admin override: limit %d, want 2", got)
		}
	})
}

func TestUploadSlotsShareFairlyBetweenUsers(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		s, _ := correctnessServer(t, database)
		s.uploadWork = make(chan struct{}, 8)
		now := time.Now().UTC()
		for range 3 {
			correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
		}
		const heavy, light = 1, 2
		// A lone user may use every slot, e.g. four bots with two parts each.
		for i := range 8 {
			if err := s.acquireUploadSlot(ctx, heavy); err != nil {
				t.Fatalf("lone user slot %d: %v", i+1, err)
			}
		}
		if err := s.acquireUploadSlot(ctx, heavy); !errors.Is(err, errUploadBusy) {
			t.Fatalf("ninth slot: %v", err)
		}
		// The second user is refused while every slot is busy...
		if err := s.acquireUploadSlot(ctx, light); !errors.Is(err, errUploadBusy) {
			t.Fatalf("light user with full server: %v", err)
		}
		// ...but the heavy user's freed slot is kept for the waiting user.
		s.releaseUploadSlot(heavy)
		if err := s.acquireUploadSlot(ctx, heavy); !errors.Is(err, errUploadBusy) {
			t.Fatalf("heavy user above its share took a freed slot: %v", err)
		}
		if err := s.acquireUploadSlot(ctx, light); err != nil {
			t.Fatalf("waiting user did not get the freed slot: %v", err)
		}
		// The heavy user drains to its share of four before it grows again.
		for range 3 {
			s.releaseUploadSlot(heavy)
		}
		if err := s.acquireUploadSlot(ctx, heavy); !errors.Is(err, errUploadBusy) {
			t.Fatalf("heavy user at its share took another slot: %v", err)
		}
		for range 3 {
			if err := s.acquireUploadSlot(ctx, light); err != nil {
				t.Fatalf("light user below its share: %v", err)
			}
		}
		if err := s.acquireUploadSlot(ctx, light); !errors.Is(err, errUploadBusy) {
			t.Fatalf("light user above its share: %v", err)
		}
		// Once the light user leaves and its refusal ages out, the heavy
		// user may use every slot again.
		for range 4 {
			s.releaseUploadSlot(light)
		}
		s.uploadSlots.Lock()
		for id := range s.uploadWaiting {
			s.uploadWaiting[id] = time.Now().Add(-2 * uploadFairWindow)
		}
		s.uploadSlots.Unlock()
		for i := range 4 {
			if err := s.acquireUploadSlot(ctx, heavy); err != nil {
				t.Fatalf("heavy user regrowing slot %d: %v", i+1, err)
			}
		}
		if len(s.uploadWork) != 8 || s.uploadUsers[heavy] != 8 || s.uploadUsers[light] != 0 {
			t.Fatalf("slot accounting: total %d, per user %v", len(s.uploadWork), s.uploadUsers)
		}
	})
}

func TestBrowserUploadsSplitAcrossBotsButProtocolUploadsDoNot(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		s, _ := correctnessServer(t, database)
		const size = 1 << 30
		begin := func(name string, parallel bool) int {
			t.Helper()
			_, parts, _, err := s.beginUpload(t.Context(), 1, uploadRequest{name: name, size: size, mtime: time.Now().UTC(), parallel: parallel})
			if err != nil {
				t.Fatal(err)
			}
			return len(parts)
		}
		if got := begin("one-bot", true); got != 1 {
			t.Fatalf("single bot browser upload has %d parts", got)
		}
		now := time.Now().UTC()
		for id := 2; id <= 4; id++ {
			correctnessSQL(t, s, "INSERT INTO accounts (kind,owner_user_id,created_at) VALUES ('bot',1,?)", now)
			correctnessSQL(t, s, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (?,1,TRUE)", id)
		}
		if got := begin("four-bots", true); got != 4 {
			t.Fatalf("four bot browser upload has %d parts, want 4", got)
		}
		if got := begin("webdav", false); got != 1 {
			t.Fatalf("protocol upload has %d parts, want 1", got)
		}
	})
}
