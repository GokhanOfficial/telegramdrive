package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

const vaultPublishJob = "vault_publish"

func (s *server) publishVaults(ctx context.Context, _ *jobs.Job) error {
	// Inactive channels still need their existing vault for recovery.
	channels, err := s.selectIDs(ctx, `SELECT id FROM channels
		WHERE is_vault_published = FALSE AND (active = TRUE OR vault_message_id IS NOT NULL)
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
		WHERE id = ? AND is_vault_published = FALSE AND (active = TRUE OR vault_message_id IS NOT NULL)`), id).
		Scan(&channel, &message, &sending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fatalError{err}
	}
	return s.withChannelAccount(ctx, id, nil, sending && message == nil, func(acct tg.AccountID) error {
		if message == nil {
			var sent tg.Message
			var err error
			if sending {
				sent, err = s.findVault(ctx, acct, channel, *text)
			} else {
				if _, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE channels SET vault_sending = TRUE WHERE id = ?"), id); err != nil {
					return fatalError{err}
				}
				sending = true
				sent, err = s.storage.SendText(ctx, acct, tg.Peer{ChannelID: channel}, *text)
				if err != nil && !errors.Is(err, tg.ErrOutcomeUnknown) {
					writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					_, clearErr := s.db.ExecContext(writeCtx, s.db.Rebind("UPDATE channels SET vault_sending = FALSE WHERE id = ?"), id)
					cancel()
					if clearErr == nil {
						sending = false
					}
				}
			}
			if err != nil {
				return err
			}
			msg := sent.Ref.MessageID
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, err := s.db.ExecContext(writeCtx, s.db.Rebind("UPDATE channels SET vault_message_id = ?, vault_sending = FALSE WHERE id = ?"), msg, id); err != nil {
				return fatalError{err}
			}
			message = &msg
		}
		ref := tg.MessageRef{Channel: channel, MessageID: *message}
		if err := s.storage.EditText(ctx, acct, ref, *text); err != nil {
			return err
		}
		if err := s.storage.Pin(ctx, acct, ref); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE channels SET is_vault_published = TRUE WHERE id = ?"), id); err != nil {
			return fatalError{err}
		}
		return nil
	})
}

func (s *server) findVault(ctx context.Context, acct tg.AccountID, channel int64, text string) (tg.Message, error) {
	top, err := tg.ProbeTopMessageID(ctx, s.storage, acct, tg.Peer{ChannelID: channel})
	if err != nil {
		return tg.Message{}, err
	}
	for end := top; end > max(top-1000, 0); end -= 100 {
		ids := make([]int, 0, 100)
		for id := end; id > max(end-100, 0); id-- {
			ids = append(ids, id)
		}
		messages, err := s.storage.GetMessages(ctx, acct, channel, ids)
		if err != nil {
			return tg.Message{}, err
		}
		for _, m := range messages {
			if !m.HasDocument && m.Text == text {
				return m, nil
			}
		}
	}
	return tg.Message{}, tg.ErrOutcomeUnknown
}
