package api

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
		if _, err := exec.LookPath("pg_dump"); err != nil {
			return jobs.Permanent{Cause: errors.New("pg_dump unavailable")}
		}
	}
	var files []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "telegramdrive-") && strings.HasSuffix(entry.Name(), ext) {
			files = append(files, entry.Name())
		}
	}
	sort.Strings(files)
	now := time.Now().UTC()
	if len(files) > 0 {
		info, err := os.Stat(filepath.Join(dir, files[len(files)-1]))
		if err != nil {
			return err
		}
		if now.Sub(info.ModTime()) < interval {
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
		return err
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

func (s *server) dumpPostgres(ctx context.Context, path string) error {
	conn, err := pgx.ParseConfig(s.config.Database.DSN)
	if err != nil {
		return errors.New("database backup connection could not be configured")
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
	cmd.Env = append(os.Environ(), "PGHOST="+conn.Host, "PGPORT="+strconv.Itoa(int(conn.Port)),
		"PGDATABASE="+conn.Database, "PGUSER="+conn.User, "PGPASSWORD="+conn.Password, "PGSSLMODE="+sslMode)
	if err := cmd.Run(); err != nil {
		return errors.New("pg_dump did not complete")
	}
	return nil
}
