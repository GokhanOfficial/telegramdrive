package api

import (
	"context"
	"database/sql"
)

const (
	defaultChannelMaxMessages = int64(1_000_000)
	activeChannelsPerUser     = 2
)

// A placement reserves one post before contacting Telegram. Recording a
// post converts its reservation to message_count in the same transaction.
const channelCapacity = `WITH channel_capacity AS (
	SELECT c.*, c.message_count + (SELECT COUNT(*) FROM upload_parts p
		WHERE p.channel_id=c.id AND p.message_id IS NULL) AS occupied
	FROM channels c WHERE c.owner_user_id = ?
) `

// Placement writers take the user's tree lock in PostgreSQL. SQLite write
// transactions already serialize them. A sequence orders the channels by
// their last assignment even when their historical message counts differ.
func (s *server) touchPlacement(ctx context.Context, tx *sql.Tx, owner, channel int64) error {
	_, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE channels SET placement_seq =
		(SELECT COALESCE(MAX(placement_seq),0)+1 FROM channels WHERE owner_user_id = ?)
		WHERE id = ?`), owner, channel)
	return err
}

// channelRoom returns how many more posts fit in the owner's active channels.
func (s *server) channelRoom(ctx context.Context, tx *sql.Tx, owner, maxMessages int64) (int64, error) {
	var room int64
	err := tx.QueryRowContext(ctx, s.db.Rebind(channelCapacity+`SELECT CAST(COALESCE(SUM(CAST(? AS BIGINT) - occupied), 0) AS BIGINT)
		FROM channel_capacity WHERE active = TRUE AND occupied < ?`), owner, maxMessages, maxMessages).Scan(&room)
	return room, err
}
