package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
)

const dbBackupJob = "database_backup"

func (s *server) backup(ctx context.Context, _ *jobs.Job) error {
	defs, err := s.settings(ctx)
	if err != nil {
		return err
	}
	interval := time.Duration(settingValue(defs, "backup-hours", int64(24))) * time.Hour
	if interval == 0 {
		return nil
	}
	keep := int(settingValue(defs, "backup-keep", int64(7)))
	dir := filepath.Join(s.config.DataDir, "backups")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	ext := ".sqlite"
	if s.db.Dialect == db.Postgres {
		ext = ".dump"
	}
	var files []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "telegramdrive-") && strings.HasSuffix(entry.Name(), ext) {
			files = append(files, entry.Name())
		}
	}
	sort.Strings(files)
	now := time.Now().UTC()
	var newest time.Time // zero until a backup exists
	if len(files) > 0 {
		info, err := os.Stat(filepath.Join(dir, files[len(files)-1]))
		if err != nil {
			return err
		}
		newest = info.ModTime()
		if now.Sub(newest) < interval {
			return nil
		}
	}
	tmp, err := os.CreateTemp(dir, ".drive-backup-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Close(); err != nil {
		return err
	}
	if s.db.Dialect == db.SQLite {
		if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", name); err != nil {
			return err
		}
	} else if err := s.dumpPostgres(ctx, name); err != nil {
		return s.reportBackupFailure(ctx, err, newest)
	}
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	err = f.Sync()
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	filename := "telegramdrive-" + now.Format("20060102T150405.000000000Z") + ext
	if err := os.Rename(name, filepath.Join(dir, filename)); err != nil {
		return err
	}
	files = append(files, filename)
	for i := 0; i < len(files)-keep; i++ {
		if err := os.Remove(filepath.Join(dir, files[i])); err != nil {
			return err
		}
	}
	return nil
}

// reportBackupFailure keeps a failure that only an operator can fix (a missing
// or too old pg_dump) from adding a dead job on every hourly run: the dead job
// already shown to the admin stands until a backup succeeds or the reason
// changes. Every other error is returned unchanged.
func (s *server) reportBackupFailure(ctx context.Context, failure error, newest time.Time) error {
	var permanent jobs.Permanent
	if !errors.As(failure, &permanent) {
		return failure
	}
	dead, err := jobs.New(s.db, nil).List(ctx, jobs.ListFilter{State: jobs.StateDead, Kind: dbBackupJob, Limit: 1})
	if err != nil {
		return errors.Join(failure, err)
	}
	if len(dead) == 1 && dead[0].LastError == failure.Error() &&
		dead[0].FinishedAt != nil && dead[0].FinishedAt.After(newest) {
		slog.Warn("database backup still failing; see the dead job", "job", dead[0].ID, "err", failure)
		return nil
	}
	return failure
}

func (s *server) dumpPostgres(ctx context.Context, path string) error {
	conn, err := pgx.ParseConfig(s.config.Database.DSN)
	if err != nil {
		return errors.New("database backup connection could not be configured")
	}
	if _, err := exec.LookPath("pg_dump"); err != nil {
		return jobs.Permanent{Cause: errors.New("pg_dump unavailable")}
	}
	// Keep the password out of command-line arguments. Preserve existing
	// libpq TLS cert/key environment and require TLS if the app does.
	sslMode := "disable"
	if conn.TLSConfig != nil {
		sslMode = "require"
		if !conn.TLSConfig.InsecureSkipVerify {
			sslMode = "verify-full"
		} else if len(conn.Fallbacks) > 0 {
			// pgx represents sslmode=prefer with a plaintext fallback
			// immediately after the TLS attempt to the same endpoint.
			fallback := conn.Fallbacks[0]
			if fallback.Host == conn.Host && fallback.Port == conn.Port && fallback.TLSConfig == nil {
				sslMode = "prefer"
			}
		}
	}
	cmd := exec.CommandContext(ctx, "pg_dump", "--format=custom", "--file", path)
	// LC_ALL=C keeps the messages matched below untranslated.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PGHOST="+conn.Host, "PGPORT="+strconv.Itoa(int(conn.Port)),
		"PGDATABASE="+conn.Database, "PGUSER="+conn.User, "PGPASSWORD="+conn.Password, "PGSSLMODE="+sslMode)
	if sslMode == "verify-full" && os.Getenv("PGSSLROOTCERT") == "" {
		// libpq does not read the system trust store unless told to, pgx does.
		cmd.Env = append(cmd.Env, "PGSSLROOTCERT="+sslRootCert(s.config.Database.DSN))
	}
	stderr := &headBuffer{limit: 4 << 10}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return pgDumpError(err, string(stderr.data), s.config.Database.DSN, conn.Password)
	}
	return nil
}

var sslRootCertParam = regexp.MustCompile(`(?:^|[?&\s])sslrootcert\s*=\s*('[^']*'|[^&\s]+)`)

// sslRootCert returns the DSN's sslrootcert, or "system" when it names none.
func sslRootCert(dsn string) string {
	m := sslRootCertParam.FindStringSubmatch(dsn)
	if m == nil {
		return "system"
	}
	value := strings.Trim(m[1], "'")
	if decoded, err := url.PathUnescape(value); err == nil && strings.Contains(dsn, "://") {
		value = decoded
	}
	return value
}

// maxPgDumpReason bounds the part of pg_dump's output kept in a job's error.
const maxPgDumpReason = 400

// pgDumpError turns a failed run into a short reason with the password and DSN
// removed. A server newer than the client is permanent: retrying cannot help.
func pgDumpError(runErr error, stderr, dsn, password string) error {
	secrets := []string{dsn, password, url.QueryEscape(password), url.PathEscape(password)}
	for _, secret := range secrets {
		if secret != "" {
			stderr = strings.ReplaceAll(stderr, secret, "[redacted]")
		}
	}
	reason := strings.Join(strings.FieldsFunc(stderr, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
	reason = strings.ToValidUTF8(strings.ReplaceAll(reason, "\x00", ""), "?")
	if len(reason) > maxPgDumpReason {
		reason = strings.ToValidUTF8(reason[:maxPgDumpReason], "") + "..."
	}
	if strings.Contains(reason, "server version mismatch") {
		return jobs.Permanent{Cause: fmt.Errorf("pg_dump is older than the PostgreSQL server: %s", reason)}
	}
	if reason == "" {
		reason = runErr.Error()
	}
	return fmt.Errorf("pg_dump did not complete: %s", reason)
}

// headBuffer keeps the first limit bytes written to it; pg_dump names the
// cause first.
type headBuffer struct {
	data  []byte
	limit int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p[:min(len(p), b.limit-len(b.data))]...)
	return len(p), nil
}
