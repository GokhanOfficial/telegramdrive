package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

func (s *server) folderSizeInterval(ctx context.Context) (time.Duration, error) {
	defs, err := s.settings(ctx)
	if err != nil {
		return 0, err
	}
	return time.Duration(settingValue(defs, "folder-size-minutes", int64(60))) * time.Minute, nil
}

func (s *server) refreshFolderSizes(ctx context.Context, _ *jobs.Job) error {
	// A queued job may outlive the setting that scheduled it.
	if interval, err := s.folderSizeInterval(ctx); err != nil || interval == 0 {
		return err
	}
	var owner int64
	for {
		err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT id FROM users WHERE id > ? ORDER BY id LIMIT 1"), owner).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.computeFolderSizes(ctx, owner); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Retry this owner on the next scheduled pass, without repeating successful work.
			slog.Error("compute folder sizes", "user_id", owner, "error", err)
		}
	}
}

type folderTotal struct {
	id, parent, bytes int64
	previous          sql.NullInt64
	children          int
}

func (s *server) computeFolderSizes(ctx context.Context, owner int64) error {
	at := time.Now().UnixMicro()
	// One statement gives both the topology and direct file totals the same snapshot.
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT n.id, COALESCE(n.parent_id,0), COALESCE(files.bytes,0), f.total_bytes
		FROM nodes n LEFT JOIN (
			SELECT parent_id, SUM(size) AS bytes FROM nodes
			WHERE user_id = ? AND kind = 'file' AND trashed_at IS NULL AND parent_id IS NOT NULL GROUP BY parent_id
		) files ON files.parent_id = n.id
		LEFT JOIN folder_stats f ON f.node_id = n.id AND NOT f.frozen
		WHERE n.user_id = ? AND n.kind = 'dir' AND n.trashed_at IS NULL`), owner, owner)
	if err != nil {
		return err
	}
	defer rows.Close()
	dirs := make(map[int64]*folderTotal)
	for rows.Next() {
		var d folderTotal
		if err := rows.Scan(&d.id, &d.parent, &d.bytes, &d.previous); err != nil {
			return err
		}
		dirs[d.id] = &d
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(dirs) == 0 {
		return nil
	}

	// Process leaves first, adding each completed subtree to its parent once.
	for _, d := range dirs {
		if parent := dirs[d.parent]; parent != nil {
			parent.children++
		}
	}
	var ready []*folderTotal
	for _, d := range dirs {
		if d.children == 0 {
			ready = append(ready, d)
		}
	}
	for i := 0; i < len(ready); i++ {
		d := ready[i]
		if parent := dirs[d.parent]; parent != nil {
			parent.bytes += d.bytes
			parent.children--
			if parent.children == 0 {
				ready = append(ready, parent)
			}
		}
	}
	if len(ready) != len(dirs) {
		return errors.New("cycle in folder tree")
	}
	changed := slices.DeleteFunc(ready, func(d *folderTotal) bool {
		return d.previous.Valid && d.previous.Int64 == d.bytes
	})
	for batch := range slices.Chunk(changed, 128) {
		if err := s.writeFolderSizes(ctx, owner, at, batch); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, s.db.Rebind(`INSERT INTO folder_size_runs(user_id,computed_at)
		SELECT id, ? FROM users WHERE id = ?
		ON CONFLICT(user_id) DO UPDATE SET computed_at = excluded.computed_at`), at, owner)
	return err
}

// Each batch is a single transaction. Lock only surviving rows while inserting
// their stats so a concurrent delete cannot invalidate the foreign key.
func (s *server) writeFolderSizes(ctx context.Context, owner, at int64, batch []*folderTotal) error {
	args := make([]any, 0, len(batch)*2+2)
	for _, d := range batch {
		args = append(args, d.id, d.bytes)
	}
	const pair = "(CAST(? AS BIGINT),CAST(? AS BIGINT))"
	query := `WITH totals(id,bytes) AS (VALUES ` + strings.Repeat(pair+",", len(batch)-1) + pair + `)
		INSERT INTO folder_stats(node_id,total_bytes,computed_at)
		SELECT n.id,t.bytes,? FROM totals t JOIN nodes n ON n.id = t.id
		WHERE n.user_id = ? AND n.kind = 'dir' AND n.trashed_at IS NULL`
	if s.db.Dialect == db.Postgres {
		query += " FOR UPDATE OF n"
	}
	query += ` ON CONFLICT(node_id) DO UPDATE SET total_bytes = excluded.total_bytes,
		computed_at = excluded.computed_at, frozen = FALSE`
	_, err := s.db.ExecContext(ctx, s.db.Rebind(query), append(args, at, owner)...)
	return err
}
