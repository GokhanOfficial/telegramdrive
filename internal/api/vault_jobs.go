package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const vaultPublishJob = "vault_publish"

// needsVault leaves out inactive channels that never had a vault message.
// One that has it, or may have it, still needs it for recovery.
const needsVault = "(active = TRUE OR vault_message_id IS NOT NULL OR vault_sending = TRUE)"

func (s *server) publishVaults(ctx context.Context, _ *jobs.Job) error {
	channels, err := s.selectIDs(ctx, `SELECT id FROM channels
		WHERE is_vault_published = FALSE AND `+needsVault+`
		ORDER BY active DESC, id`)
	if err != nil {
		return err
	}
	var run sweep
	for _, id := range channels {
		err := s.publishVault(ctx, id)
		if stop := stopError(ctx, err); stop != nil {
			return stop
		}
		if err != nil {
			run.fail(fmt.Errorf("vault of channel %d: %w", id, err))
		}
	}
	return run.result()
}

// publishVault posts, updates and pins a channel's vault message.
//
// vault_sending is set while a post may be under way, so a run that finds it
// set does not know whether the previous one posted. It looks for the message
// first and posts again if there is none to find: a duplicate is harmless, a
// channel without a vault is not. vault_message_id keeps the old message until
// its replacement is recorded. A run posts at most once.
func (s *server) publishVault(ctx context.Context, id int64) error {
	s.vaultMu.Lock()
	defer s.vaultMu.Unlock()
	var encoded string
	err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT value_json FROM settings WHERE key = ?"), encryptionSetting).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fatalError{err}
	}
	var text *string
	if err := json.Unmarshal([]byte(encoded), &text); err != nil {
		return fatalError{err}
	}
	if text == nil {
		return nil
	}
	var channel int64
	var message *int
	var sending bool
	// The channel may have been deleted or deactivated since it was listed.
	err = s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT telegram_id, vault_message_id, vault_sending FROM channels
		WHERE id = ? AND is_vault_published = FALSE AND `+needsVault), id).
		Scan(&channel, &message, &sending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fatalError{err}
	}
	record := func(msg int) error {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := s.db.ExecContext(writeCtx, s.db.Rebind("UPDATE channels SET vault_message_id = ?, vault_sending = FALSE WHERE id = ?"), msg, id); err != nil {
			return fatalError{err}
		}
		message = &msg
		return nil
	}
	current := false // the message is known to exist and to have the text
	if sending {
		found, err := s.recoverVault(ctx, id, channel, *text)
		if err != nil {
			return err
		}
		message = nil
		if found != 0 {
			if err := record(found); err != nil {
				return err
			}
			current = true
		}
	}
	return s.withChannelAccount(ctx, id, nil, false, func(acct tg.AccountID) error {
		if message != nil && !current {
			err := s.storage.EditText(ctx, acct, tg.MessageRef{Channel: channel, MessageID: *message}, *text)
			switch {
			case err == nil:
				current = true
			case errors.Is(err, tg.ErrNotFound):
				slog.Warn("vault message is gone, posting it again", "channel_id", id, "message_id", *message)
				message = nil
			default:
				return err
			}
		}
		if message == nil {
			msg, err := s.sendVault(ctx, acct, id, channel, *text)
			if err != nil {
				return err
			}
			if err := record(msg); err != nil {
				return err
			}
			current = true
		}
		if err := s.storage.Pin(ctx, acct, tg.MessageRef{Channel: channel, MessageID: *message}); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE channels SET is_vault_published = TRUE WHERE id = ?"), id); err != nil {
			return fatalError{err}
		}
		return nil
	})
}

// sendVault posts the vault message. Unless the post certainly failed,
// vault_sending stays set until the caller records the message.
func (s *server) sendVault(ctx context.Context, acct tg.AccountID, id, channel int64, text string) (int, error) {
	if _, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE channels SET vault_sending = TRUE WHERE id = ?"), id); err != nil {
		return 0, fatalError{err}
	}
	sent, err := s.storage.SendText(ctx, acct, tg.Peer{ChannelID: channel}, text)
	if err != nil && !errors.Is(err, tg.ErrOutcomeUnknown) {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// If this fails too, the next run looks for a message in vain.
		_, _ = s.db.ExecContext(writeCtx, s.db.Rebind("UPDATE channels SET vault_sending = FALSE WHERE id = ?"), id)
	}
	return sent.Ref.MessageID, err
}

// recoverVault looks for the vault message of a post with an unknown outcome
// and returns its id, or 0 if there is none to find. Only bots search. A
// channel no bot can read counts as searched, but a paused bot is waited for.
func (s *server) recoverVault(ctx context.Context, id, channel int64, text string) (int, error) {
	var found int
	err := s.withChannelAccount(ctx, id, nil, true, func(acct tg.AccountID) error {
		var err error
		found, err = s.findVault(ctx, acct, channel, text)
		return err
	})
	if _, paused := pauseEnd(err); !paused && stopError(ctx, err) == nil &&
		(errors.Is(err, tg.ErrForbidden) || errors.Is(err, tg.ErrAuthRevoked)) {
		return 0, nil
	}
	return found, err
}

// findVault searches the channel's newest messages and returns 0 if none is
// the vault.
func (s *server) findVault(ctx context.Context, acct tg.AccountID, channel int64, text string) (int, error) {
	// An approximate top may miss the message, which only costs a duplicate.
	top, err := tg.ProbeTopMessageID(ctx, s.storage, acct, tg.Peer{ChannelID: channel})
	if err != nil && !errors.Is(err, tg.ErrProbeApproximate) {
		return 0, err
	}
	for end := top; end > max(top-1000, 0); end -= 100 {
		ids := make([]int, 0, 100)
		for id := end; id > max(end-100, 0); id-- {
			ids = append(ids, id)
		}
		messages, err := s.storage.GetMessages(ctx, acct, channel, ids)
		if err != nil {
			return 0, err
		}
		for _, m := range messages {
			if !m.HasDocument && m.Text == text {
				return m.Ref.MessageID, nil
			}
		}
	}
	return 0, nil
}
