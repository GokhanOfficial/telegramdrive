// Package dbtest runs database tests against every supported dialect.
//
// SQLite always runs, against a fresh file in a temporary directory.
// PostgreSQL runs only when TEST_POSTGRES_DSN is set; each test gets its own
// freshly created schema (selected through search_path) that is dropped when
// the test finishes, so tests never see each other's rows.
package dbtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

// PostgresDSNEnv names the environment variable holding the PostgreSQL DSN
// used by tests. Tests skip PostgreSQL when it is empty.
const PostgresDSNEnv = "TEST_POSTGRES_DSN"

// ForEachDSN runs fn as a subtest per dialect with a driver name and a DSN
// pointing at an empty, isolated database. Nothing is opened or migrated;
// use it for tests that need to control db.Open themselves.
func ForEachDSN(t *testing.T, fn func(t *testing.T, driver, dsn string)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		fn(t, "sqlite", filepath.Join(t.TempDir(), "test.db"))
	})
	base := os.Getenv(PostgresDSNEnv)
	t.Run("postgres", func(t *testing.T) {
		if base == "" {
			t.Skip(PostgresDSNEnv + " not set")
		}
		fn(t, "postgres", freshPostgresSchema(t, base))
	})
}

// ForEachDialect runs fn as a subtest per dialect with an opened, fully
// migrated database. The database is closed when the subtest finishes.
func ForEachDialect(t *testing.T, fn func(t *testing.T, d *db.DB)) {
	t.Helper()
	ForEachDSN(t, func(t *testing.T, driver, dsn string) {
		d, err := db.Open(context.Background(), driver, dsn)
		if err != nil {
			t.Fatalf("open %s: %v", driver, err)
		}
		t.Cleanup(func() { d.Close() })
		fn(t, d)
	})
}

// freshPostgresSchema creates a uniquely named schema, registers its removal
// with t.Cleanup and returns base with search_path pointing at it.
func freshPostgresSchema(t *testing.T, base string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	t.Cleanup(func() { admin.Close() })

	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	schema := "test_" + hex.EncodeToString(b[:])
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	// Cleanups run LIFO, so the schema is dropped after every handle the
	// test opened on it (registered later) has been closed.
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	return withSearchPath(t, base, schema)
}

func withSearchPath(t *testing.T, dsn, schema string) string {
	t.Helper()
	if !strings.Contains(dsn, "://") {
		// keyword/value form
		return dsn + " search_path=" + schema
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse %s: %v", PostgresDSNEnv, err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}
