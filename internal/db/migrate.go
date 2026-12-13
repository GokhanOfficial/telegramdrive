package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/sqlite/*.sql migrations/postgres/*.sql
var migrationsFS embed.FS

// migrate applies every pending embedded migration for d's dialect. It is
// idempotent. On PostgreSQL a session advisory lock serialises concurrent
// migrators (several instances starting at once).
func migrate(ctx context.Context, d *DB) error {
	var (
		dialect goose.Dialect
		dir     string
		// Independently numbered feature branches can ship disjoint
		// migrations before both sets become available in a combined build.
		opts = []goose.ProviderOption{goose.WithAllowOutofOrder(true)}
	)
	switch d.Dialect {
	case SQLite:
		dialect, dir = goose.DialectSQLite3, "migrations/sqlite"
	case Postgres:
		dialect, dir = goose.DialectPostgres, "migrations/postgres"
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return fmt.Errorf("db: migration lock: %w", err)
		}
		opts = append(opts, goose.WithSessionLocker(locker))
	default:
		return fmt.Errorf("db: no migrations for %v", d.Dialect)
	}
	fsys, err := fs.Sub(migrationsFS, dir)
	if err != nil {
		return err
	}
	p, err := goose.NewProvider(dialect, d.DB, fsys, opts...)
	if err != nil {
		return fmt.Errorf("db: migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("db: migrate %v: %w", d.Dialect, err)
	}
	return d.backfillNameFold(ctx)
}
