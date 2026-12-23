package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// A backup must not need the pool's only connection: a transaction holds it
// here, as any request does while a real backup runs.
func TestVacuumIntoDoesNotUseThePool(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	d, err := Open(ctx, "sqlite", filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	const insert = "INSERT INTO users (username, created_at) VALUES (?, ?)"
	if _, err := d.ExecContext(ctx, insert, "committed", time.Now()); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(dir, "copy.db")
	if err := d.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, insert, "uncommitted", time.Now()); err != nil {
			return err
		}
		return d.VacuumInto(ctx, copied)
	}); err != nil {
		t.Fatal(err)
	}
	b, err := Open(ctx, "sqlite", copied)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var names string
	if err := b.QueryRowContext(ctx, "SELECT GROUP_CONCAT(username) FROM users").Scan(&names); err != nil || names != "committed" {
		t.Fatalf("users in the copy = %q, %v", names, err)
	}
}
