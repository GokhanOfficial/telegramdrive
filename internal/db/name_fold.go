package db

import (
	"context"
	"database/sql"

	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
)

// Claim the migration marker in the same transaction as the corrections.
// Concurrent starters wait for the claim, and rollback restores it on failure.
func (d *DB) backfillNameFold(ctx context.Context) error {
	var pending bool
	if err := d.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM settings WHERE key = 'migration.node_name_fold')").Scan(&pending); err != nil {
		return err
	}
	if !pending {
		return nil
	}
	return d.InTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE key = 'migration.node_name_fold'")
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		var last int64
		for {
			rows, err := tx.QueryContext(ctx, d.Rebind("SELECT id, name, name_fold FROM nodes WHERE id > ? ORDER BY id LIMIT 512"), last)
			if err != nil {
				return err
			}
			// Close the cursor before issuing updates on the same connection.
			type correction struct {
				id         int64
				name, fold string
			}
			var changes []correction
			start := last
			for rows.Next() {
				var name, old string
				if err := rows.Scan(&last, &name, &old); err != nil {
					rows.Close()
					return err
				}
				if fold := textfold.FoldName(name); fold != old {
					changes = append(changes, correction{last, name, fold})
				}
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if last == start {
				return nil
			}
			for _, c := range changes {
				if _, err := tx.ExecContext(ctx, d.Rebind("UPDATE nodes SET name_fold = ? WHERE id = ? AND name = ?"), c.fold, c.id, c.name); err != nil {
					return err
				}
			}
		}
	})
}
