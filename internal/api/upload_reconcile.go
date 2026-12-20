package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

var errPostedPartNotFound = errors.New("no matching document in the recorded channel range")

func (s *server) markPartSending(ctx context.Context, id int64, p *uploadPart) error {
	return s.markPartSendingCaption(ctx, id, p, nil)
}

// markPartSendingCaption also records the digest of the caption about to be
// posted. A retry of an uncertain send clears it: either attempt's message
// may be the one reconciled.
func (s *server) markPartSendingCaption(ctx context.Context, id int64, p *uploadPart, digest []byte) error {
	digestExpr := "?"
	if s.db.Dialect == db.Postgres {
		digestExpr = "CAST(? AS BYTEA)"
	}
	_, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE upload_parts SET sending = TRUE, send_scan_next = NULL,
		send_floor = CASE WHEN sending THEN send_floor
			ELSE (SELECT max_message_id FROM channels WHERE channels.id = upload_parts.channel_id) END,
		caption_digest = CASE WHEN sending THEN NULL ELSE `+digestExpr+` END
		WHERE upload_id = ? AND part_no = ?`), digest, id, p.No)
	return err
}

// An exact upper bound is taken once per scan. Persist the next unread ID
// after each successful batch so pauses, fallbacks and restarts continue
// from the failed batch. For sends already pending before send_floor was
// added, only scanning back to ID 1 can establish absence.
func (s *server) findPostedPart(ctx context.Context, u upload, p *uploadPart, peer tg.Peer) (tg.Message, error) {
	var found tg.Message
	if p.Channel == nil {
		return found, tg.ErrOutcomeUnknown
	}
	var owned bool
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM channels
		WHERE id = ? AND owner_user_id = ? AND telegram_id = ?)`), *p.Channel, u.Owner, peer.ChannelID).Scan(&owned)
	if err != nil {
		return found, err
	}
	if !owned {
		return found, tg.ErrOutcomeUnknown
	}
	err = s.withChannelAccount(ctx, *p.Channel, p.Account, true, func(account tg.AccountID) error {
		var err error
		found, err = s.scanPostedPart(ctx, u, p, peer, account)
		return err
	})
	if errors.Is(err, tg.ErrForbidden) || errors.Is(err, tg.ErrAuthRevoked) {
		// channelReaders omits paused accounts. Preserve their retry
		// deadline when no available reader could finish the scan.
		var until time.Time
		err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT a.paused_until FROM accounts a
			JOIN account_channels ac ON ac.account_id = a.id
			JOIN channels c ON c.id = ac.channel_id AND c.owner_user_id = a.owner_user_id
			WHERE c.id = ? AND ac.is_admin = TRUE AND a.enabled = TRUE AND a.kind = 'bot' AND a.paused_until > ?
			ORDER BY a.paused_until LIMIT 1`), *p.Channel, time.Now().UTC()).Scan(&until)
		switch {
		case err == nil:
			return found, accounts.ErrNoAccount{RetryAt: until}
		case !errors.Is(err, sql.ErrNoRows):
			return found, err
		default:
			return found, fmt.Errorf("%w: no Telegram account can reconcile the channel", tg.ErrOutcomeUnknown)
		}
	}
	return found, err
}

func (s *server) scanPostedPart(ctx context.Context, u upload, p *uploadPart, peer tg.Peer, account tg.AccountID) (tg.Message, error) {
	const batch, maxBatches = 100, 40
	if p.SendScanNext == nil {
		top, err := tg.ProbeTopMessageID(ctx, s.storage, account, peer)
		if err != nil {
			return tg.Message{}, err
		}
		next := int64(top)
		if err := s.checkpointSendScan(ctx, u.ID, p, &next); err != nil {
			return tg.Message{}, err
		}
	}
	floor := int64(0)
	if p.SendFloor != nil {
		floor = *p.SendFloor
	}
	for i := 0; *p.SendScanNext > floor && i < maxBatches; i++ {
		end := *p.SendScanNext
		next := max(end-batch, floor)
		ids := make([]int, 0, end-next)
		for id := end; id > next; id-- {
			ids = append(ids, int(id))
		}
		messages, err := s.storage.GetMessages(ctx, account, peer.ChannelID, ids)
		if err != nil {
			return tg.Message{}, err
		}
		for _, message := range messages {
			if !message.HasDocument {
				continue
			}
			var key *tgcrypto.MasterKey
			if strings.HasPrefix(message.Caption, "#tgd1e ") {
				master, err := s.masterKey()
				if err != nil {
					return tg.Message{}, err
				}
				key = &master
			}
			c, err := caption.Parse(message.Caption, key)
			if err == nil && c.ID == u.UID && c.Part == p.No {
				return message, nil
			}
		}
		if err := s.checkpointSendScan(ctx, u.ID, p, &next); err != nil {
			return tg.Message{}, err
		}
	}
	if *p.SendScanNext > floor {
		return tg.Message{}, jobs.RetryAfter{At: time.Now().Add(time.Second), Cause: tg.ErrOutcomeUnknown}
	}
	if err := s.checkpointSendScan(ctx, u.ID, p, nil); err != nil {
		return tg.Message{}, err
	}
	return tg.Message{}, errPostedPartNotFound
}

func (s *server) checkpointSendScan(ctx context.Context, id int64, p *uploadPart, next *int64) error {
	_, err := s.db.ExecContext(ctx, s.db.Rebind("UPDATE upload_parts SET send_scan_next = ? WHERE upload_id = ? AND part_no = ?"), next, id, p.No)
	if err == nil {
		p.SendScanNext = next
	}
	return err
}
