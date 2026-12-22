package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// writeConfig writes a YAML config file into a temp dir and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Database.Driver != "sqlite" {
		t.Errorf("Database.Driver = %q, want sqlite", cfg.Database.Driver)
	}
	if cfg.HTTP.Address != "127.0.0.1:8080" {
		t.Errorf("HTTP.Address = %q, want 127.0.0.1:8080", cfg.HTTP.Address)
	}
	if cfg.Spool.MaxBytes != 5<<30 {
		t.Errorf("Spool.MaxBytes = %d, want %d", cfg.Spool.MaxBytes, int64(5<<30))
	}
	if len(cfg.Locked()) != 0 {
		t.Errorf("Locked() = %v, want empty", cfg.Locked())
	}
}

func TestEnvOverridesFile(t *testing.T) {
	path := writeConfig(t, "http:\n  address: \":9000\"\n")
	t.Setenv("TELEGRAMDRIVE_HTTP_ADDRESS", ":9100")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.Address != ":9100" {
		t.Errorf("HTTP.Address = %q, want :9100", cfg.HTTP.Address)
	}
	if !cfg.Locked()["http.address"] {
		t.Errorf("Locked()[http.address] = false, want true; Locked() = %v", cfg.Locked())
	}
}

func TestFileValueIsLocked(t *testing.T) {
	path := writeConfig(t, "telegram:\n  app-id: 12345\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Telegram.AppID != 12345 {
		t.Errorf("Telegram.AppID = %d, want 12345", cfg.Telegram.AppID)
	}
	locked := cfg.Locked()
	if !locked["telegram.app-id"] {
		t.Errorf("Locked()[telegram.app-id] = false, want true")
	}
	if locked["http.address"] {
		t.Errorf("Locked()[http.address] = true for a key set by neither file nor env")
	}
}

func TestEnvKebabKeyMapping(t *testing.T) {
	t.Setenv("TELEGRAMDRIVE_TELEGRAM_APP_ID", "42")
	t.Setenv("TELEGRAMDRIVE_MEMORY_UPLOAD_BUFFER_BYTES", "33554432")
	t.Setenv("TELEGRAMDRIVE_CRYPTO_REQUIRE_UNLOCK", "true")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Telegram.AppID != 42 {
		t.Errorf("Telegram.AppID = %d, want 42", cfg.Telegram.AppID)
	}
	if cfg.Memory.UploadBufferBytes != 32<<20 {
		t.Errorf("Memory.UploadBufferBytes = %d, want %d", cfg.Memory.UploadBufferBytes, 32<<20)
	}
	if !cfg.Crypto.RequireUnlock {
		t.Errorf("Crypto.RequireUnlock = false, want true")
	}
	for _, key := range []string{"telegram.app-id", "memory.upload-buffer-bytes", "crypto.require-unlock"} {
		if !cfg.Locked()[key] {
			t.Errorf("Locked()[%s] = false, want true", key)
		}
	}
}

func TestMalformedEnvIsReadableError(t *testing.T) {
	t.Setenv("TELEGRAMDRIVE_TELEGRAM_APP_ID", "abc")

	_, err := Load("")
	if err == nil {
		t.Fatal("Load succeeded, want error for non-integer app id")
	}
	if !strings.Contains(err.Error(), "telegram.app-id") {
		t.Errorf("error %q does not mention telegram.app-id", err)
	}
}

func TestUnknownEnvVarIsError(t *testing.T) {
	t.Setenv("TELEGRAMDRIVE_HTTP_PORT", "abc")

	_, err := Load("")
	if err == nil {
		t.Fatal("Load succeeded, want error for unknown env var")
	}
	if !strings.Contains(err.Error(), "TELEGRAMDRIVE_HTTP_PORT") {
		t.Errorf("error %q does not name TELEGRAMDRIVE_HTTP_PORT", err)
	}
}

func TestUnknownFileKeyIsError(t *testing.T) {
	path := writeConfig(t, "http:\n  adress: \":9000\"\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load succeeded, want error for misspelled key")
	}
	if !strings.Contains(err.Error(), "http.adress") {
		t.Errorf("error %q does not name http.adress", err)
	}
}

func TestMalformedFileValueIsError(t *testing.T) {
	path := writeConfig(t, "spool:\n  max-bytes: lots\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load succeeded, want error for non-integer max-bytes")
	}
	if !strings.Contains(err.Error(), "spool.max-bytes") {
		t.Errorf("error %q does not mention spool.max-bytes", err)
	}
}

func TestMissingFileIsError(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if err == nil {
		t.Fatal("Load succeeded for a missing config file")
	}
}

func TestValidateRejectsUnknownDriver(t *testing.T) {
	path := writeConfig(t, "database:\n  driver: mysql\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load succeeded, want error for driver mysql")
	}
	if !strings.Contains(err.Error(), "database.driver") {
		t.Errorf("error %q does not mention database.driver", err)
	}
}

func TestValidatePostgresRequiresDSN(t *testing.T) {
	path := writeConfig(t, "database:\n  driver: postgres\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load succeeded, want error for postgres without dsn")
	}
	if !strings.Contains(err.Error(), "database.dsn") {
		t.Errorf("error %q does not mention database.dsn", err)
	}
}

func TestDerivedPathsFollowDataDir(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "store")
	t.Setenv("TELEGRAMDRIVE_DATA_DIR", dataDir)

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(dataDir, "telegramdrive.db"); cfg.Database.DSN != want {
		t.Errorf("Database.DSN = %q, want %q", cfg.Database.DSN, want)
	}
	if want := filepath.Join(dataDir, "master.key"); cfg.Crypto.KeyFile != want {
		t.Errorf("Crypto.KeyFile = %q, want %q", cfg.Crypto.KeyFile, want)
	}
	locked := cfg.Locked()
	if !locked["data-dir"] {
		t.Errorf("Locked()[data-dir] = false, want true")
	}
	if locked["database.dsn"] || locked["crypto.key-file"] {
		t.Errorf("derived defaults must not be locked; Locked() = %v", locked)
	}
}

func TestExplicitPathsBeatDerivedDefaults(t *testing.T) {
	path := writeConfig(t, "data-dir: /srv/td\ncrypto:\n  key-file: /etc/td/master.key\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Crypto.KeyFile != "/etc/td/master.key" {
		t.Errorf("Crypto.KeyFile = %q, want /etc/td/master.key", cfg.Crypto.KeyFile)
	}
	if want := filepath.Join("/srv/td", "telegramdrive.db"); cfg.Database.DSN != want {
		t.Errorf("Database.DSN = %q, want %q", cfg.Database.DSN, want)
	}
}

func TestLockedReturnsCopy(t *testing.T) {
	t.Setenv("TELEGRAMDRIVE_LOG_LEVEL", "debug")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg.Locked()["http.address"] = true
	if cfg.Locked()["http.address"] {
		t.Error("mutating the map returned by Locked() changed the config's locked set")
	}
}

func TestEmptySectionKeepsDefaults(t *testing.T) {
	// A section whose keys are all commented out parses as null.
	path := writeConfig(t, "http:\n  # address: \":9000\"\nspool: {}\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.Address != "127.0.0.1:8080" {
		t.Errorf("HTTP.Address = %q, want default 127.0.0.1:8080", cfg.HTTP.Address)
	}
	if cfg.Spool.MaxBytes != 5<<30 {
		t.Errorf("Spool.MaxBytes = %d, want default", cfg.Spool.MaxBytes)
	}
}

func TestDownloadCacheConfig(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DownloadCache.MaxBytes != 0 {
		t.Fatal("the disk cache should be opt-in")
	}
	path := writeConfig(t, "download-cache:\n  max-bytes: 4194304\n  min-free-bytes: 1048576\n")
	t.Setenv("TELEGRAMDRIVE_DOWNLOAD_CACHE_MAX_BYTES", "8388608")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DownloadCache.MaxBytes != 8388608 || cfg.DownloadCache.MinFreeBytes != 1048576 {
		t.Fatalf("incorrect cache limits: %+v", cfg.DownloadCache)
	}
	t.Setenv("TELEGRAMDRIVE_DOWNLOAD_CACHE_MAX_BYTES", "-1")
	t.Setenv("TELEGRAMDRIVE_DOWNLOAD_CACHE_MIN_FREE_BYTES", "-1")
	_, err = Load(path)
	if err == nil || !strings.Contains(err.Error(), "download-cache.max-bytes") || !strings.Contains(err.Error(), "download-cache.min-free-bytes") {
		t.Fatalf("expected both negative limits to be rejected, got %v", err)
	}
}

func TestNegativeDownloadCacheLimitIsRejected(t *testing.T) {
	_, err := Load(writeConfig(t, "download-cache:\n  max-bytes: -1\n"))
	if err == nil || !strings.Contains(err.Error(), "download-cache.max-bytes: must not be negative") {
		t.Fatalf("expected a negative-limit error, got %v", err)
	}
}

func TestUploadBufferBudgetMustFitOneSlot(t *testing.T) {
	t.Setenv("TELEGRAMDRIVE_MEMORY_UPLOAD_BUFFER_BYTES", strconv.Itoa(UploadSlotBytes-1))
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "memory.upload-buffer-bytes") {
		t.Fatalf("expected upload budget validation error, got %v", err)
	}
	t.Setenv("TELEGRAMDRIVE_MEMORY_UPLOAD_BUFFER_BYTES", strconv.Itoa(UploadSlotBytes))
	if _, err := Load(""); err != nil {
		t.Fatalf("one-slot budget rejected: %v", err)
	}
}

func TestKratosConfig(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kratos.AdminRole != "admin" || len(cfg.Kratos.Emails()) != 0 {
		t.Fatalf("unexpected defaults: %+v", cfg.Kratos)
	}
	err = cfg.Kratos.Require()
	if err == nil || !strings.Contains(err.Error(), "KRATOS_PUBLIC_URL") || !strings.Contains(err.Error(), "KRATOS_INTERNAL_URL") {
		t.Fatalf("missing Kratos settings: %v", err)
	}

	t.Setenv("KRATOS_PUBLIC_URL", "https://id.example.com/")
	t.Setenv("KRATOS_INTERNAL_URL", "http://ory-kratos:4433/")
	t.Setenv("PORTAL_SETTINGS_URL", "https://auth.example.com/settings")
	t.Setenv("ADMIN_ROLE_NAME", "operator")
	t.Setenv("ADMIN_EMAILS", "ada@example.com, grace@example.com")
	cfg, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	want := KratosConfig{PublicURL: "https://id.example.com", InternalURL: "http://ory-kratos:4433",
		PortalSettingsURL: "https://auth.example.com/settings", AdminRole: "operator",
		AdminEmails: "ada@example.com, grace@example.com"}
	if cfg.Kratos != want || cfg.Kratos.Require() != nil || cfg.Kratos.ProxyPath() != "" || len(cfg.Kratos.Emails()) != 2 {
		t.Fatalf("Kratos config = %+v", cfg.Kratos)
	}

	// Compose passes unset optional variables on as empty.
	t.Setenv("KRATOS_PUBLIC_URL", "/_auth/")
	t.Setenv("ADMIN_ROLE_NAME", "")
	t.Setenv("ADMIN_EMAILS", "")
	cfg, err = Load("")
	if err != nil || cfg.Kratos.ProxyPath() != "/_auth" || cfg.Kratos.AdminRole != "admin" {
		t.Fatalf("bundled Kratos config = %+v, %v", cfg.Kratos, err)
	}

	for _, bad := range []string{"/api", "/webdav", "/a/b", "/..", "ftp://id.example.com", "id.example.com", "https://user:pass@id.example.com"} {
		t.Setenv("KRATOS_PUBLIC_URL", bad)
		if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "kratos.public-url") {
			t.Errorf("KRATOS_PUBLIC_URL=%s accepted: %v", bad, err)
		}
	}
}

// Leftovers of the former sign-in must not go unnoticed.
func TestRemovedOIDCVariablesAreRejected(t *testing.T) {
	t.Setenv("TELEGRAMDRIVE_OIDC_ENABLED", "true")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "TELEGRAMDRIVE_OIDC_ENABLED") {
		t.Fatalf("got %v", err)
	}
}

func TestArchiveLimits(t *testing.T) {
	cfg, err := Load(writeConfig(t, "data-dir: /drive\narchive:\n  max-entries: 7\n"))
	if err != nil || cfg.Archive.MaxEntries != 7 || cfg.Archive.SpoolDir != "/drive/archive-spool" {
		t.Fatal(cfg, err)
	}
	for k, v := range map[string]string{"MAX_MEMORY_BYTES": "123", "MAX_DISK_BYTES": "456", "MAX_ENTRIES": "5", "MAX_TOTAL_BYTES": "789", "MAX_RATIO": "3", "SPOOL_DIR": "/work"} {
		t.Setenv("TELEGRAMDRIVE_ARCHIVE_"+k, v)
	}
	cfg, err = Load("")
	if err != nil || cfg.Archive != (ArchiveConfig{123, 456, 5, 789, 3, "/work"}) {
		t.Fatal(cfg, err)
	}
	t.Setenv("TELEGRAMDRIVE_ARCHIVE_MAX_RATIO", "0")
	if _, err = Load(""); err == nil {
		t.Fatal("zero ratio accepted")
	}
}

func TestFolderSizeMinutes(t *testing.T) {
	const key = "TELEGRAMDRIVE_RUNTIME_FOLDER_SIZE_MINUTES"
	for _, minutes := range []int{-1, 0, 10080, 10081} {
		t.Setenv(key, strconv.Itoa(minutes))
		cfg, err := Load("")
		if minutes < 0 || minutes > 10080 {
			if err == nil || !strings.Contains(err.Error(), "runtime.folder-size-minutes") {
				t.Fatalf("%d: expected validation error, got %v", minutes, err)
			}
		} else if err != nil || cfg.Runtime.FolderSizeMinutes != minutes {
			t.Fatalf("%d: expected configured interval, got %v", minutes, err)
		}
	}
}
