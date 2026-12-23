// Package db opens the TelegramDrive metadata database (SQLite or
// PostgreSQL), applies the embedded migrations and offers the few helpers
// that paper over dialect differences: placeholder rebinding and
// transactions with the right locking mode.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// Dialect identifies the SQL dialect of an open database.
type Dialect int

const (
	SQLite Dialect = iota
	Postgres
)

func (d Dialect) String() string {
	switch d {
	case SQLite:
		return "sqlite"
	case Postgres:
		return "postgres"
	}
	return "Dialect(" + strconv.Itoa(int(d)) + ")"
}

// DB is an open, migrated database.
type DB struct {
	*sql.DB
	Dialect Dialect

	sqliteDSN string // for connections outside the pool
}

// sqliteParams are appended to every SQLite DSN.
//
//   - WAL, busy_timeout and foreign_keys are applied per connection.
//   - _txlock=immediate makes BeginTx issue BEGIN IMMEDIATE, so a
//     transaction takes the write lock up front instead of failing with
//     SQLITE_BUSY when it later upgrades from read to write.
//   - _time_format=sqlite with _timezone=UTC stores every time.Time as
//     "2006-01-02 15:04:05.999999999+00:00" text converted to UTC (so text
//     comparison is time order) and reads it back in UTC.
const sqliteParams = "_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)" +
	"&_txlock=immediate&_time_format=sqlite&_timezone=UTC"

// Open connects to the database selected by driver ("sqlite" or "postgres")
// and dsn, verifies the connection and applies pending migrations.
//
// For SQLite, dsn is a file path or file: URI; the pool is limited to one
// connection, which serialises all access. Do not use the *DB inside an
// InTx callback on SQLite: the callback's transaction holds that connection.
func Open(ctx context.Context, driver, dsn string) (*DB, error) {
	var (
		d   *DB
		err error
	)
	switch driver {
	case "sqlite":
		d, err = openSQLite(dsn)
	case "postgres":
		d, err = openPostgres(dsn)
	default:
		return nil, fmt.Errorf("db: unknown driver %q (want sqlite or postgres)", driver)
	}
	if err != nil {
		return nil, err
	}
	if err := d.PingContext(ctx); err != nil {
		d.Close()
		return nil, fmt.Errorf("db: connect %s: %w", driver, err)
	}
	if err := migrate(ctx, d); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func openSQLite(dsn string) (*DB, error) {
	if dsn == "" {
		return nil, errors.New("db: empty sqlite dsn")
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + sqliteParams
	s, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("db: open sqlite: %w", err)
	}
	s.SetMaxOpenConns(1)
	return &DB{DB: s, Dialect: SQLite, sqliteDSN: dsn}, nil
}

// VacuumInto writes a compacted copy of the SQLite database to path, which
// must be missing or empty. It reads one snapshot over a connection of its
// own: copying takes as long as the database is large, and on the pool's only
// connection every request would wait for it.
func (d *DB) VacuumInto(ctx context.Context, path string) error {
	if d.Dialect != SQLite {
		return errors.New("db: VACUUM INTO needs sqlite")
	}
	source := d.DB
	// An in-memory database exists only inside its connection.
	if !strings.Contains(d.sqliteDSN, ":memory:") && !strings.Contains(d.sqliteDSN, "mode=memory") {
		own, err := sql.Open("sqlite", d.sqliteDSN)
		if err != nil {
			return fmt.Errorf("db: open sqlite: %w", err)
		}
		defer own.Close()
		source = own
	}
	if _, err := source.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return fmt.Errorf("db: vacuum into: %w", err)
	}
	return nil
}

func openPostgres(dsn string) (*DB, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("db: parse postgres dsn: %w", err)
	}
	s := stdlib.OpenDB(*cfg, stdlib.OptionAfterConnect(func(_ context.Context, c *pgx.Conn) error {
		c.TypeMap().RegisterType(&pgtype.Type{
			Name:  "timestamp",
			OID:   pgtype.TimestampOID,
			Codec: &utcTimestampCodec{},
		})
		return nil
	}))
	// Up to eight concurrent uploads can each hold two lock connections
	// while using a third for metadata. Leave room for requests and workers.
	s.SetMaxOpenConns(32)
	s.SetMaxIdleConns(8)
	s.SetConnMaxIdleTime(5 * time.Minute)
	return &DB{DB: s, Dialect: Postgres}, nil
}

// utcTimestampCodec is pgx's timestamp codec, except that time.Time
// parameters are converted to UTC first. The stock codec keeps the wall
// clock and drops the zone, which would store a non-UTC time.Time as the
// wrong instant in a TIMESTAMP (without time zone) column.
type utcTimestampCodec struct {
	pgtype.TimestampCodec
}

func (c *utcTimestampCodec) PlanEncode(m *pgtype.Map, oid uint32, format int16, value any) pgtype.EncodePlan {
	if _, ok := value.(time.Time); ok {
		next := c.TimestampCodec.PlanEncode(m, oid, format, pgtype.Timestamp{})
		if next == nil {
			return nil
		}
		return utcTimeEncodePlan{next: next}
	}
	return c.TimestampCodec.PlanEncode(m, oid, format, value)
}

type utcTimeEncodePlan struct{ next pgtype.EncodePlan }

func (p utcTimeEncodePlan) Encode(value any, buf []byte) ([]byte, error) {
	return p.next.Encode(pgtype.Timestamp{Time: value.(time.Time).UTC(), Valid: true}, buf)
}

// Rebind converts '?' placeholders to the dialect's form: unchanged for
// SQLite, $1, $2, ... for PostgreSQL. Question marks inside single-quoted
// string literals are left alone.
func (d *DB) Rebind(query string) string {
	if d.Dialect != Postgres || !strings.Contains(query, "?") {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	n, inString := 0, false
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case c == '\'':
			inString = !inString // '' escapes toggle twice, staying in the literal
		case c == '?' && !inString:
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// InTx runs fn in a transaction, committing if fn returns nil and rolling
// back otherwise (including when fn panics, after which the panic resumes).
// On SQLite the transaction starts with BEGIN IMMEDIATE.
func (d *DB) InTx(ctx context.Context, fn func(*sql.Tx) error) (err error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) && err != nil {
			err = errors.Join(err, fmt.Errorf("db: rollback: %w", rbErr))
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	committed = true
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit: %w", err)
	}
	return nil
}
