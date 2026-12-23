package api

import (
	"errors"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const testVaultText = "#tgdvault1 test"

func vaultDrive(t *testing.T, database *db.DB) *maintenanceDrive {
	d := newMaintenanceDrive(t, database)
	correctnessSQL(t, d.server, "UPDATE settings SET value_json = ? WHERE key = ?", `"`+testVaultText+`"`, encryptionSetting)
	correctnessSQL(t, d.server, "UPDATE channels SET active = FALSE WHERE telegram_id <> 100")
	return d
}

// vaults returns the ids of channel 100's vault messages.
func (d *maintenanceDrive) vaults() []int {
	d.t.Helper()
	top, err := tg.ProbeTopMessageID(d.t.Context(), d.fake, 1, tg.Peer{ChannelID: 100})
	if err != nil {
		d.t.Fatal(err)
	}
	var ids []int
	for id := 1; id <= top; id++ {
		messages, err := d.fake.GetMessages(d.t.Context(), 1, 100, []int{id})
		if err != nil {
			d.t.Fatal(err)
		}
		if len(messages) == 1 && messages[0].Text == testVaultText {
			ids = append(ids, id)
		}
	}
	return ids
}

func (d *maintenanceDrive) wantVault(count int) {
	d.t.Helper()
	ids := d.vaults()
	pinned := d.fake.Pinned(100)
	if len(ids) != count || pinned != ids[count-1] || d.queryInt(`SELECT COUNT(*) FROM channels WHERE telegram_id = 100
		AND is_vault_published = TRUE AND vault_sending = FALSE AND vault_message_id = ?`, pinned) != 1 {
		d.t.Fatalf("vault messages %v, want %d; pinned %d", ids, count, pinned)
	}
}

// A run died, or lost the answer, after the message may have been posted.
func TestVaultPublishResolvesUnknownPost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		posted bool
		newer  int // messages posted after it
		noBot  bool
		active bool
		want   int
	}{
		{name: "found", posted: true, newer: 3, active: true, want: 1},
		{name: "never posted", active: true, want: 1},
		{name: "too old to find", posted: true, newer: 1001, active: true, want: 2},
		{name: "no bot to search", posted: true, noBot: true, active: true, want: 2},
		{name: "channel deactivated", posted: true, active: false, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				d := vaultDrive(t, database)
				send := func(text string) {
					if _, err := d.fake.SendText(ctx, 1, tg.Peer{ChannelID: 100}, text); err != nil {
						t.Fatal(err)
					}
				}
				if tc.posted {
					send(testVaultText)
				}
				for range tc.newer {
					send("other")
				}
				correctnessSQL(t, d.server, "UPDATE channels SET vault_sending = TRUE, active = ? WHERE telegram_id = 100", tc.active)
				if tc.noBot {
					correctnessSQL(t, d.server, "UPDATE accounts SET kind = 'user', is_premium = TRUE WHERE id = 1")
				}
				if err := d.publishVaults(ctx, nil); err != nil {
					t.Fatal(err)
				}
				if reads := d.fake.Stats().Calls["GetMessages"]; tc.noBot && reads != 0 {
					t.Fatalf("a user session read the channel %d times", reads)
				}
				d.wantVault(tc.want)
				if err := d.publishVaults(ctx, nil); err != nil {
					t.Fatal(err)
				}
				d.wantVault(tc.want)
			})
		})
	}
}

// A paused bot will be able to search, so it is waited for.
func TestVaultPublishWaitsForPausedSearcher(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		d := vaultDrive(t, database)
		if _, err := d.fake.SendText(ctx, 1, tg.Peer{ChannelID: 100}, testVaultText); err != nil {
			t.Fatal(err)
		}
		correctnessSQL(t, d.server, "UPDATE channels SET vault_sending = TRUE WHERE telegram_id = 100")
		d.fault.setFault(failChannels(tg.FloodWait{Seconds: 3600}, 100))
		wantPause(t, d.publishVaults(ctx, nil), 3600)
		wantPause(t, d.publishVaults(ctx, nil), 3600)
		d.heal()
		if err := d.publishVaults(ctx, nil); err != nil {
			t.Fatal(err)
		}
		d.wantVault(1)
	})
}

// A passphrase change finds the message deleted in Telegram.
func TestVaultPublishReplacesDeletedMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
		send   error // of the first repost
	}{
		{"active", true, nil},
		{"inactive", false, nil},
		{"inactive, repost rejected", false, errors.New("rpc rejected")},
		{"inactive, repost unanswered", false, tg.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
				ctx := t.Context()
				d := vaultDrive(t, database)
				if err := d.publishVaults(ctx, nil); err != nil {
					t.Fatal(err)
				}
				d.wantVault(1)
				if err := d.fake.DeleteMessages(ctx, 1, 100, d.vaults()); err != nil {
					t.Fatal(err)
				}
				correctnessSQL(t, d.server, "UPDATE channels SET is_vault_published = FALSE, active = ? WHERE telegram_id = 100", tc.active)
				if tc.send != nil {
					d.fake.FailNext("SendText", tc.send)
					if err := d.publishVaults(ctx, nil); !errors.Is(err, tc.send) {
						t.Fatalf("run = %v, want %v", err, tc.send)
					}
				}
				// Runs that cannot finish keep using the message they posted.
				for range 2 {
					d.fake.FailNext("Pin", tg.ErrForbidden)
					if err := d.publishVaults(ctx, nil); !errors.Is(err, tg.ErrForbidden) {
						t.Fatalf("run = %v, want forbidden", err)
					}
				}
				if err := d.publishVaults(ctx, nil); err != nil {
					t.Fatal(err)
				}
				d.wantVault(1)
			})
		})
	}
}
