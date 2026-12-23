package api

import (
	"context"
	"crypto/rand"
	"errors"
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
		skipWithoutTool(t, dbtest.PostgresDSNEnv+" not set")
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
			skipWithoutTool(t, tool+" is required for the backup round trip")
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
			skipWithoutTool(t, fmt.Sprintf("%s %d does not match PostgreSQL server %d", tool, clientMajor, serverMajor))
		}
	}

	for _, sslMode := range []string{"disable", "prefer"} {
		t.Run(sslMode, func(t *testing.T) {
			testPostgresBackupJobRestores(t, admin, baseDSN, sslMode)
		})
	}
}

// requireToolsEnv is set in CI, where a missing external tool must fail the
// run instead of skipping the test.
const requireToolsEnv = "TEST_REQUIRE_TOOLS"

func skipWithoutTool(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv(requireToolsEnv) != "" {
		t.Fatalf("%s (%s is set)", reason, requireToolsEnv)
	}
	t.Skip(reason)
}

// fakePgDump puts a pg_dump on PATH that runs the given shell script.
func fakePgDump(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pg_dump"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestPgDumpFailureReason(t *testing.T) {
	const password = "s3cret/p@ss"
	dsn := "postgres://drive:" + url.QueryEscape(password) + "@db.example.com:5432/drive?sslmode=disable"
	s := &server{config: &config.Config{Database: config.DatabaseConfig{Driver: "postgres", DSN: dsn}}}
	dump := func(script string) error {
		t.Helper()
		fakePgDump(t, script)
		return s.dumpPostgres(t.Context(), filepath.Join(t.TempDir(), "out"))
	}
	var permanent jobs.Permanent

	err := dump(`echo "pg_dump: error: aborting because of server version mismatch" >&2
echo "pg_dump: detail: server version: 18.1; pg_dump version: 17.6" >&2
exit 1
`)
	if !errors.As(err, &permanent) || !strings.Contains(err.Error(), "server version: 18.1; pg_dump version: 17.6") {
		t.Fatalf("version mismatch = %v; want a permanent error naming both versions", err)
	}

	// Whatever the client prints, neither secret reaches the job.
	err = dump(`echo "pg_dump: error: password $PGPASSWORD rejected for ` + dsn + `" >&2
exit 1
`)
	if errors.As(err, &permanent) {
		t.Fatalf("connection failure must stay retryable: %v", err)
	}
	for _, secret := range []string{password, url.QueryEscape(password), dsn} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks a secret: %v", err)
		}
	}
	if !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("error lost the reason: %v", err)
	}

	err = dump(`i=0; while [ $i -lt 2000 ]; do echo "pg_dump: error: noise" >&2; i=$((i+1)); done; exit 1
`)
	if len(err.Error()) > maxPgDumpReason+64 {
		t.Fatalf("reason is not bounded: %d bytes", len(err.Error()))
	}

	t.Setenv("PATH", t.TempDir())
	if err := s.dumpPostgres(t.Context(), "out"); !errors.As(err, &permanent) || !strings.Contains(err.Error(), "pg_dump unavailable") {
		t.Fatalf("missing client = %v", err)
	}
}

func TestPgDumpTrustsSystemRootsForVerifyFull(t *testing.T) {
	t.Setenv("PGSSLROOTCERT", "")
	for dsn, want := range map[string]string{
		"postgres://u@db.example.com/d?sslmode=verify-full":                              "system",
		"postgres://u@db.example.com/d?sslmode=verify-full&sslrootcert=%2Fdata%2Fca.pem": "/data/ca.pem",
		"host=db.example.com sslmode=verify-full sslrootcert='/data/my ca.pem'":          "/data/my ca.pem",
	} {
		if got := sslRootCert(dsn); got != want {
			t.Errorf("sslRootCert(%q) = %q, want %q", dsn, got, want)
		}
	}
}

func TestPermanentBackupFailureLeavesOneDeadJob(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		s := &server{db: d}
		q := jobs.New(d, nil)
		var newest time.Time
		run := func(cause string) string {
			t.Helper()
			id, err := q.Enqueue(ctx, dbBackupJob, nil, jobs.Dedupe(dbBackupJob))
			if err != nil {
				t.Fatal(err)
			}
			workerCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				jobs.Run(workerCtx, q, map[string]jobs.Handler{dbBackupJob: func(ctx context.Context, _ *jobs.Job) error {
					return s.reportBackupFailure(ctx, jobs.Permanent{Cause: errors.New(cause)}, newest)
				}}, jobs.WorkerOpts{})
			}()
			defer func() { stop(); <-done }()
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				job, err := q.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if job.State == jobs.StateDead || job.State == jobs.StateDone {
					return job.State
				}
			}
			t.Fatal("backup job did not finish")
			return ""
		}
		for i, step := range []struct {
			cause, want string
		}{
			{"pg_dump unavailable", jobs.StateDead},
			{"pg_dump unavailable", jobs.StateDone}, // the next hourly run
			{"pg_dump is older than the PostgreSQL server", jobs.StateDead},
		} {
			if got := run(step.cause); got != step.want {
				t.Fatalf("run %d (%s) = %s, want %s", i, step.cause, got, step.want)
			}
		}
		// A successful backup since then makes the same failure news again.
		newest = time.Now().Add(time.Second)
		if got := run("pg_dump is older than the PostgreSQL server"); got != jobs.StateDead {
			t.Fatalf("failure after a successful backup = %s, want dead", got)
		}
	})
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
	if _, err := source.ExecContext(ctx, `INSERT INTO users (username, role, created_at)
		VALUES ('backup-owner', 'admin', CURRENT_TIMESTAMP)`); err != nil {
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
