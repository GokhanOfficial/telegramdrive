package api

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

func TestPostgresBackupJobRestores(t *testing.T) {
	baseDSN := os.Getenv(dbtest.PostgresDSNEnv)
	if baseDSN == "" {
		t.Skip(dbtest.PostgresDSNEnv + " not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatalf("connect to test PostgreSQL: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	var serverVersion int
	if err := admin.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&serverVersion); err != nil {
		t.Fatalf("read PostgreSQL version: %v", err)
	}
	for _, tool := range []string{"pg_dump", "pg_restore"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for the backup round trip", tool)
		}
		out, err := exec.CommandContext(ctx, tool, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("%s --version: %v: %s", tool, err, out)
		}
		var clientMajor int
		if _, err := fmt.Sscanf(string(out), tool+" (PostgreSQL) %d", &clientMajor); err != nil {
			t.Fatalf("read %s version from %q: %v", tool, out, err)
		}
		if serverMajor := serverVersion / 10000; clientMajor != serverMajor {
			t.Skipf("%s %d does not match PostgreSQL server %d", tool, clientMajor, serverMajor)
		}
	}

	for _, sslMode := range []string{"disable", "prefer"} {
		t.Run(sslMode, func(t *testing.T) {
			testPostgresBackupJobRestores(t, admin, baseDSN, sslMode)
		})
	}
}

func testPostgresBackupJobRestores(t *testing.T, admin *pgx.Conn, baseDSN, sslMode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// The job dumps the whole database, so isolate source and restore in
	// their own databases on the test server instead of sharing a schema.
	sourceName := createBackupTestDatabase(t, ctx, admin)
	targetName := createBackupTestDatabase(t, ctx, admin)
	sourceDSN := backupTestDSN(t, baseDSN, sourceName, sslMode)
	source, err := db.Open(ctx, "postgres", sourceDSN)
	if err != nil {
		t.Fatalf("open backup source: %v", err)
	}
	t.Cleanup(func() { _ = source.Close() })
	if _, err := source.ExecContext(ctx, `INSERT INTO users (username, password_hash, role, created_at)
		VALUES ('backup-owner', 'fixture-hash', 'admin', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("seed backup source: %v", err)
	}

	s := &server{db: source, config: &config.Config{
		DataDir:  t.TempDir(),
		Database: config.DatabaseConfig{Driver: "postgres", DSN: sourceDSN},
	}}
	q := jobs.New(source, nil)
	id, err := q.Enqueue(ctx, dbBackupJob, nil, jobs.Dedupe(dbBackupJob))
	if err != nil {
		t.Fatalf("enqueue backup: %v", err)
	}
	workerCtx, stop := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		jobs.Run(workerCtx, q, map[string]jobs.Handler{dbBackupJob: s.backup}, jobs.WorkerOpts{MaxAttempts: 1})
	}()
	defer func() {
		stop()
		<-workerDone
	}()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		job, err := q.Get(ctx, id)
		if err != nil {
			t.Fatalf("get backup job: %v", err)
		}
		if job.State == "done" {
			break
		}
		if job.State == "dead" {
			t.Fatalf("backup job failed: %s", job.LastError)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("wait for backup job: %v (last state %s)", ctx.Err(), job.State)
		}
	}

	backupDir := filepath.Join(s.config.DataDir, "backups")
	files, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatalf("read backup directory: %v", err)
	}
	if len(files) != 1 || !strings.HasPrefix(files[0].Name(), "telegramdrive-") || !strings.HasSuffix(files[0].Name(), ".dump") {
		t.Fatalf("expected one published backup archive, got %v", files)
	}
	targetCfg := admin.Config()
	targetCfg.Database = targetName
	restore := exec.CommandContext(ctx, "pg_restore", "--exit-on-error", "--dbname", targetName, filepath.Join(backupDir, files[0].Name()))
	restore.Env = append(os.Environ(), "PGHOST="+targetCfg.Host, "PGPORT="+strconv.Itoa(int(targetCfg.Port)),
		"PGUSER="+targetCfg.User, "PGPASSWORD="+targetCfg.Password, "PGSSLMODE="+sslMode)
	if out, err := restore.CombinedOutput(); err != nil {
		t.Fatalf("restore backup: %v: %s", err, out)
	}

	target, err := pgx.ConnectConfig(ctx, targetCfg)
	if err != nil {
		t.Fatalf("connect to restored database: %v", err)
	}
	t.Cleanup(func() { _ = target.Close(context.Background()) })
	var username, role string
	if err := target.QueryRow(ctx, "SELECT username, role FROM public.users WHERE username = 'backup-owner'").Scan(&username, &role); err != nil {
		t.Fatalf("read restored user: %v", err)
	}
	if username != "backup-owner" || role != "admin" {
		t.Fatalf("restored user = (%q, %q), want (backup-owner, admin)", username, role)
	}
}

func createBackupTestDatabase(t *testing.T, ctx context.Context, admin *pgx.Conn) string {
	t.Helper()
	name := "backup_test_" + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+identifier+" TEMPLATE template0"); err != nil {
		t.Fatalf("create backup test database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP DATABASE "+identifier); err != nil {
			t.Errorf("drop backup test database: %v", err)
		}
	})
	return name
}

func backupTestDSN(t *testing.T, base, name, sslMode string) string {
	t.Helper()
	if !strings.HasPrefix(base, "postgres://") && !strings.HasPrefix(base, "postgresql://") {
		return base + " dbname=" + name + " sslmode=" + sslMode
	}
	dsn, err := url.Parse(base)
	if err != nil {
		t.Fatal("parse PostgreSQL test DSN")
	}
	dsn.Path = "/" + name
	dsn.RawPath = ""
	params := dsn.Query()
	params.Del("dbname")
	params.Del("database")
	params.Del("ssl")
	params.Set("sslmode", sslMode)
	dsn.RawQuery = params.Encode()
	return dsn.String()
}
