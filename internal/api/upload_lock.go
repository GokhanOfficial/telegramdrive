package api

import (
	"context"
	"database/sql"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// lockUpload coordinates lifecycle operations for an upload, including when
// a PostgreSQL worker can claim a job from a different API process.
func (s *server) lockUpload(ctx context.Context, id int64, wait bool) (func(), error) {
	lock := &s.uploadLocks[uint64(id)%uint64(len(s.uploadLocks))]
	if wait {
		lock.Lock()
	} else if !lock.TryLock() {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		lock.Unlock()
		return nil, err
	}
	if s.db.Dialect != db.Postgres {
		return lock.Unlock, nil
	}
	tx, closeTx, err := s.beginAdvisoryLock(ctx)
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	release := func() {
		closeTx()
		lock.Unlock()
	}
	acquired := true
	if wait {
		_, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(-$1::bigint)", id)
	} else {
		err = tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(-$1::bigint)", id).Scan(&acquired)
	}
	if err != nil || !acquired {
		release()
		return nil, err
	}
	return release, nil
}

// lockSharedUploadPart lets separate parts stream concurrently while
// excluding finalization and cleanup, and admits one writer for each part.
func (s *server) lockSharedUploadPart(ctx context.Context, id int64, no int) (func(), error) {
	if s.db.Dialect != db.Postgres {
		return func() {}, nil
	}
	tx, release, err := s.beginAdvisoryLock(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(-$1::bigint)", id); err != nil {
		release()
		return nil, err
	}
	var acquired bool
	err = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(
		hashtextextended(format('tgd-upload-part:%s:%s', $1::bigint, $2::bigint), 0) & 9223372036854775807)`, id, no).Scan(&acquired)
	if err != nil || !acquired {
		release()
		return nil, err
	}
	return release, nil
}

func (s *server) lockAccountPart(ctx context.Context, id int64, limit int) (func(), error) {
	if s.db.Dialect != db.Postgres {
		return func() {}, nil
	}
	tx, release, err := s.beginAdvisoryLock(ctx)
	if err != nil {
		return nil, err
	}
	for slot := 1; slot <= limit; slot++ {
		var acquired bool
		err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(
			hashtextextended(format('tgd-account-part:%s:%s', $1::bigint, $2::integer), 0) & 9223372036854775807)`, id, slot).Scan(&acquired)
		if err != nil {
			release()
			return nil, err
		}
		if acquired {
			return release, nil
		}
	}
	release()
	return nil, nil
}

// The transaction owns only advisory locks. Application writes use other
// connections. A canceled request can still record the Telegram outcome
// while it owns the lock, then release it with the rollback.
func (s *server) beginAdvisoryLock(ctx context.Context) (*sql.Tx, func(), error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return tx, func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}, nil
}
