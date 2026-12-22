// Package config loads TelegramDrive configuration from built-in defaults,
// an optional YAML file and TELEGRAMDRIVE_* environment variables, in that
// order of precedence (later sources win).
package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// EnvPrefix is the prefix every configuration environment variable carries.
const EnvPrefix = "TELEGRAMDRIVE_"

// Config is the fully resolved application configuration.
type Config struct {
	HTTP     HTTPConfig     `koanf:"http"`
	Database DatabaseConfig `koanf:"database"`
	DataDir  string         `koanf:"data-dir"`
	Crypto   CryptoConfig   `koanf:"crypto"`
	Telegram TelegramConfig `koanf:"telegram"`
	Log      LogConfig      `koanf:"log"`
	Archive  ArchiveConfig  `koanf:"archive"`
	Spool    SpoolConfig    `koanf:"spool"`
	Memory   MemoryConfig   `koanf:"memory"`
	Runtime  RuntimeConfig  `koanf:"runtime"`
	Kratos   KratosConfig   `koanf:"kratos"`

	DownloadCache DownloadCacheConfig `koanf:"download-cache"`

	locked  map[string]bool
	sources map[string]string
}

// HTTPConfig configures the HTTP listener.
type HTTPConfig struct {
	Address string `koanf:"address"`
}

// DatabaseConfig selects the database backend.
type DatabaseConfig struct {
	Driver string `koanf:"driver"` // "sqlite" or "postgres"
	DSN    string `koanf:"dsn"`
}

// CryptoConfig locates the master key and controls unlock behaviour.
type CryptoConfig struct {
	KeyFile       string `koanf:"key-file"`
	RequireUnlock bool   `koanf:"require-unlock"`
}

// TelegramConfig configures the Telegram storage backend.
type TelegramConfig struct {
	Backend string              `koanf:"backend"` // "remote" or "fake"
	AppID   int                 `koanf:"app-id"`
	AppHash string              `koanf:"app-hash"`
	Proxy   TelegramProxyConfig `koanf:"proxy" yaml:"proxy"`
}

// LogConfig configures logging.
type LogConfig struct {
	Level string `koanf:"level"` // "debug", "info", "warn" or "error"
}

type ArchiveConfig struct {
	MaxMemoryBytes int64  `koanf:"max-memory-bytes" json:"max_memory_bytes"`
	MaxDiskBytes   int64  `koanf:"max-disk-bytes" json:"max_disk_bytes"`
	MaxEntries     int64  `koanf:"max-entries" json:"max_entries"`
	MaxTotalBytes  int64  `koanf:"max-total-bytes" json:"max_total_bytes"`
	MaxRatio       int64  `koanf:"max-ratio" json:"max_ratio"`
	SpoolDir       string `koanf:"spool-dir" json:"-"`
}

// SpoolConfig configures the optional on-disk upload spool.
type SpoolConfig struct {
	Enabled  bool   `koanf:"enabled"`
	Dir      string `koanf:"dir"`
	MaxBytes int64  `koanf:"max-bytes"`
}

// DownloadCacheConfig bounds the optional on-disk download window cache.
type DownloadCacheConfig struct {
	MaxBytes     int64 `koanf:"max-bytes"`
	MinFreeBytes int64 `koanf:"min-free-bytes"`
}

// UploadSlotBytes is the buffer budget for one streaming Telegram part: a
// plaintext segment and two pipelined ciphertext segments with their spanning
// pieces (see api.pieceBuffers), about 25.1 MiB.
const UploadSlotBytes = 26 << 20

// MemoryConfig bounds in-memory buffering.
type MemoryConfig struct {
	UploadBufferBytes int64 `koanf:"upload-buffer-bytes"`
}

// RuntimeConfig supplies defaults or operator-locked values for settings
// that can otherwise be changed in the admin panel.
type RuntimeConfig struct {
	DownloadPrefetch   int    `koanf:"download-prefetch"`
	ChannelMaxMessages int64  `koanf:"channel-max-messages"`
	PartBytes          int64  `koanf:"part-bytes"`
	ChunkBytes         int64  `koanf:"chunk-bytes"`
	DedupMinBytes      int64  `koanf:"dedup-min-bytes"`
	UploadConcurrency  int    `koanf:"upload-concurrency"`
	FolderSizeMinutes  int    `koanf:"folder-size-minutes"`
	TrashDays          int    `koanf:"trash-days"`
	CaptionMode        string `koanf:"caption-mode"`
	BackupHours        int    `koanf:"backup-hours"`
	BackupKeep         int    `koanf:"backup-keep"`
}

// KratosConfig points at the Ory Kratos server that owns every browser
// identity and session, and decides who is an administrator.
type KratosConfig struct {
	// PublicURL is how browsers reach the Kratos public API: the http(s) URL of
	// a central Kratos, or a path such as /_auth on this origin, which the
	// server then proxies to InternalURL.
	PublicURL string `koanf:"public-url"`
	// InternalURL is how this server reaches the Kratos public API.
	InternalURL string `koanf:"internal-url"`
	// PortalSettingsURL links to a central account portal. Empty keeps account
	// security inside the app, on the Kratos settings flow.
	PortalSettingsURL string `koanf:"portal-settings-url"`
	// AdminRole is the identity metadata_public.role that grants admin.
	AdminRole string `koanf:"admin-role"`
	// AdminEmails is a comma-separated fallback list of verified addresses.
	AdminEmails string `koanf:"admin-emails"`
}

// plainEnv names the variables that carry no TELEGRAMDRIVE_ prefix. They are
// shared by every app that signs in through the same Kratos.
var plainEnv = map[string]string{
	"kratos.public-url":          "KRATOS_PUBLIC_URL",
	"kratos.internal-url":        "KRATOS_INTERNAL_URL",
	"kratos.portal-settings-url": "PORTAL_SETTINGS_URL",
	"kratos.admin-role":          "ADMIN_ROLE_NAME",
	"kratos.admin-emails":        "ADMIN_EMAILS",
}

var proxyPathPattern = regexp.MustCompile(`^/[A-Za-z0-9_-]+$`)

// ProxyPath is the path the server proxies to Kratos, or "" when browsers
// reach a central Kratos directly.
func (c KratosConfig) ProxyPath() string {
	if strings.HasPrefix(c.PublicURL, "/") {
		return c.PublicURL
	}
	return ""
}

// Emails returns the entries of AdminEmails.
func (c KratosConfig) Emails() []string {
	return strings.FieldsFunc(c.AdminEmails, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// Require reports whether sign-in is configured. Only the server needs it;
// recovery and the other commands run without Kratos.
func (c KratosConfig) Require() error {
	var errs []error
	if c.PublicURL == "" {
		errs = append(errs, errors.New("config: KRATOS_PUBLIC_URL (kratos.public-url) must be set, for example /_auth or https://id.example.com"))
	}
	if c.InternalURL == "" {
		errs = append(errs, errors.New("config: KRATOS_INTERNAL_URL (kratos.internal-url) must be set, for example http://kratos:4433"))
	}
	return errors.Join(errs...)
}

// Default file names placed under the data directory when the corresponding
// path is not configured explicitly.
const (
	defaultSQLiteFile = "telegramdrive.db"
	defaultKeyFile    = "master.key"
)

func defaults() map[string]any {
	return map[string]any{
		"http.address":                 "127.0.0.1:8080",
		"database.driver":              "sqlite",
		"database.dsn":                 "",
		"data-dir":                     "./data",
		"crypto.key-file":              "",
		"crypto.require-unlock":        false,
		"telegram.backend":             "remote",
		"telegram.app-id":              0,
		"telegram.app-hash":            "",
		"log.level":                    "info",
		"archive.spool-dir":            "",
		"archive.max-memory-bytes":     int64(1073741824),
		"archive.max-disk-bytes":       int64(10737418240),
		"archive.max-entries":          int64(10000),
		"archive.max-total-bytes":      int64(53687091200),
		"archive.max-ratio":            int64(200),
		"spool.enabled":                false,
		"spool.dir":                    "",
		"spool.max-bytes":              int64(5 << 30),
		"memory.upload-buffer-bytes":   int64(256 << 20),
		"runtime.download-prefetch":    2,
		"runtime.channel-max-messages": int64(1_000_000),
		"runtime.part-bytes":           int64(2000 << 20),
		"runtime.chunk-bytes":          int64(16 << 20),
		"runtime.dedup-min-bytes":      int64(50_000_000),
		"runtime.upload-concurrency":   3,
		"runtime.folder-size-minutes":  60,
		"runtime.trash-days":           30,
		"runtime.caption-mode":         "plain",
		"runtime.backup-hours":         24,
		"runtime.backup-keep":          7,
		"kratos.public-url":            "",
		"kratos.internal-url":          "",
		"kratos.portal-settings-url":   "",
		"kratos.admin-role":            "admin",
		"kratos.admin-emails":          "",

		"download-cache.max-bytes":      int64(0),
		"download-cache.min-free-bytes": int64(0),
	}
}

// Load resolves the configuration. An empty path skips the file layer; a
// non-empty path must point to a readable YAML file. Keys set by the file or
// by the environment are recorded and reported by Locked.
func Load(path string) (*Config, error) {
	known := knownKeys()
	known["telegram.proxy"] = reflect.String // legacy URL
	locked := make(map[string]bool)

	k := koanf.New(".")
	if err := k.Load(confmap.Provider(defaults(), "."), nil); err != nil {
		return nil, fmt.Errorf("config: load defaults: %w", err)
	}

	if path != "" {
		if err := loadFile(k, path, known, locked); err != nil {
			return nil, err
		}
	}
	if err := loadEnv(k, os.Environ(), known, locked); err != nil {
		return nil, err
	}

	cfg := &Config{}
	if err := k.UnmarshalWithConf("", cfg, koanf.UnmarshalConf{Tag: "koanf"}); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	cfg.locked = locked
	cfg.sources = make(map[string]string)
	for key := range locked {
		cfg.sources[key] = "file"
		if _, ok := os.LookupEnv(envName(key)); ok {
			cfg.sources[key] = "env"
		}
	}
	for key, source := range cfg.sources {
		if strings.HasPrefix(key, "telegram.proxy.") && cfg.sources["telegram.proxy"] != "env" {
			cfg.sources["telegram.proxy"] = source
		}
	}
	cfg.deriveDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func setValue(k *koanf.Koanf, key string, val any) error {
	if key == "telegram.proxy" {
		raw, ok := val.(string)
		if !ok {
			return errors.New("expected a proxy URL or mapping")
		}
		p, err := ParseProxyURL(raw)
		if err != nil {
			return errors.New("invalid Telegram proxy URL")
		}
		val = map[string]any{"type": p.Type, "host": p.Host, "port": p.Port, "username": p.Username, "password": p.Password, "secret": ""}
	}
	return k.Set(key, val)
}

// loadFile merges the known keys of a YAML file into k. Unknown keys are
// rejected so that typos do not silently fall back to defaults.
func loadFile(k *koanf.Koanf, path string, known map[string]reflect.Kind, locked map[string]bool) error {
	fk := koanf.New(".")
	if err := fk.Load(file.Provider(path), yaml.Parser()); err != nil {
		return fmt.Errorf("config: read %s: %w", path, err)
	}

	var errs []error
	for _, key := range fk.Keys() {
		val := fk.Get(key)
		if _, ok := known[key]; !ok {
			// A section with all keys commented out parses as null or {}.
			if isEmptySection(val) {
				continue
			}
			errs = append(errs, fmt.Errorf("config: %s: unknown key %q", path, key))
			continue
		}
		if key == "telegram.proxy" {
			if raw, ok := val.(string); ok && raw == "" {
				continue
			}
		}
		if err := setValue(k, key, val); err != nil {
			errs = append(errs, fmt.Errorf("config: %s: set %s: %w", path, key, err))
			continue
		}
		locked[key] = true
	}
	return errors.Join(errs...)
}

func isEmptySection(v any) bool {
	if v == nil {
		return true
	}
	m, ok := v.(map[string]any)
	return ok && len(m) == 0
}

// loadEnv applies TELEGRAMDRIVE_* variables and the ones in plainEnv. Each
// known key is normalised (dots and dashes become underscores, upper-cased)
// and matched exactly against the variable name without its prefix.
func loadEnv(k *koanf.Koanf, environ []string, known map[string]reflect.Kind, locked map[string]bool) error {
	byEnv := make(map[string]string, len(known))
	for key := range known {
		byEnv[envName(key)] = key
	}

	slices.Sort(environ)
	var errs []error
	for _, kv := range environ {
		name, raw, _ := strings.Cut(kv, "=")
		prefixed := strings.HasPrefix(name, EnvPrefix)
		key, ok := byEnv[name]
		if !ok && !prefixed {
			continue
		}
		if !ok {
			errs = append(errs, fmt.Errorf("config: environment variable %s does not match any configuration key", name))
			continue
		}
		if raw == "" && !prefixed {
			continue // Compose passes unset optional variables on as empty.
		}
		if raw == "" {
			errs = append(errs, fmt.Errorf("config: environment variable %s must not be empty", name))
			continue
		}
		val, err := parseEnvValue(known[key], raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("config: environment variable %s: invalid value %q for %s: %w", name, raw, key, err))
			continue
		}
		if err := setValue(k, key, val); err != nil {
			errs = append(errs, fmt.Errorf("config: environment variable %s: set %s: %w", name, key, err))
			continue
		}
		locked[key] = true
	}
	return errors.Join(errs...)
}

func envName(key string) string {
	if name, ok := plainEnv[key]; ok {
		return name
	}
	return EnvPrefix + strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key))
}

func parseEnvValue(kind reflect.Kind, raw string) (any, error) {
	switch kind {
	case reflect.String:
		return raw, nil
	case reflect.Bool:
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, errors.New("expected a boolean (true or false)")
		}
		return v, nil
	case reflect.Int, reflect.Int64:
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, errors.New("expected an integer")
		}
		return v, nil
	default:
		return nil, fmt.Errorf("unsupported field kind %s", kind)
	}
}

// knownKeys walks Config's koanf tags and returns every leaf key with its kind.
func knownKeys() map[string]reflect.Kind {
	keys := make(map[string]reflect.Kind)
	var walk func(t reflect.Type, prefix string)
	walk = func(t reflect.Type, prefix string) {
		for f := range t.Fields() {
			tag := f.Tag.Get("koanf")
			if tag == "" || !f.IsExported() {
				continue
			}
			if f.Type.Kind() == reflect.Struct {
				walk(f.Type, prefix+tag+".")
				continue
			}
			keys[prefix+tag] = f.Type.Kind()
		}
	}
	walk(reflect.TypeFor[Config](), "")
	return keys
}

// deriveDefaults fills paths that default to locations under DataDir.
func (c *Config) deriveDefaults() {
	c.Kratos.PublicURL = strings.TrimRight(strings.TrimSpace(c.Kratos.PublicURL), "/")
	c.Kratos.InternalURL = strings.TrimRight(strings.TrimSpace(c.Kratos.InternalURL), "/")
	c.Kratos.PortalSettingsURL = strings.TrimSpace(c.Kratos.PortalSettingsURL)
	if c.Archive.SpoolDir == "" {
		c.Archive.SpoolDir = filepath.Join(c.DataDir, "archive-spool")
	}
	if c.Database.DSN == "" && c.Database.Driver == "sqlite" {
		c.Database.DSN = filepath.Join(c.DataDir, defaultSQLiteFile)
	}
	if c.Crypto.KeyFile == "" {
		c.Crypto.KeyFile = filepath.Join(c.DataDir, defaultKeyFile)
	}
}

// Validate reports every invalid setting, naming each offending key.
func (c *Config) Validate() error {
	var errs []error
	bad := func(key, format string, args ...any) {
		errs = append(errs, fmt.Errorf("config: %s: %s", key, fmt.Sprintf(format, args...)))
	}

	if c.HTTP.Address == "" {
		bad("http.address", "must not be empty")
	}
	switch c.Database.Driver {
	case "sqlite", "postgres":
		if c.Database.DSN == "" {
			bad("database.dsn", "must be set when database.driver is %q", c.Database.Driver)
		}
	default:
		bad("database.driver", "unsupported driver %q (want sqlite or postgres)", c.Database.Driver)
	}
	if c.DataDir == "" {
		bad("data-dir", "must not be empty")
	}
	if _, err := c.Telegram.Proxy.Normalize(); err != nil {
		bad("telegram.proxy", "%s", err)
	}
	switch c.Telegram.Backend {
	case "remote", "fake":
	default:
		bad("telegram.backend", "unsupported backend %q (want remote or fake)", c.Telegram.Backend)
	}
	if c.Telegram.AppID < 0 {
		bad("telegram.app-id", "must not be negative")
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		bad("log.level", "unsupported level %q (want debug, info, warn or error)", c.Log.Level)
	}
	if c.Archive.MaxMemoryBytes <= 0 {
		bad("archive.max-memory-bytes", "must be positive")
	}
	if c.Archive.MaxDiskBytes <= 0 {
		bad("archive.max-disk-bytes", "must be positive")
	}
	if c.Archive.MaxEntries <= 0 {
		bad("archive.max-entries", "must be positive")
	}
	if c.Archive.MaxTotalBytes <= 0 {
		bad("archive.max-total-bytes", "must be positive")
	}
	if c.Archive.MaxRatio <= 0 {
		bad("archive.max-ratio", "must be positive")
	}
	if c.Spool.Enabled && c.Spool.Dir == "" {
		bad("spool.dir", "must be set when spool.enabled is true")
	}
	if c.Spool.MaxBytes <= 0 {
		bad("spool.max-bytes", "must be positive")
	}
	if c.Memory.UploadBufferBytes < UploadSlotBytes {
		bad("memory.upload-buffer-bytes", "must fit one upload slot (%d bytes)", UploadSlotBytes)
	}
	if c.DownloadCache.MaxBytes < 0 {
		bad("download-cache.max-bytes", "must not be negative")
	}
	if c.DownloadCache.MinFreeBytes < 0 {
		bad("download-cache.min-free-bytes", "must not be negative")
	}
	if c.Runtime.DownloadPrefetch < 0 || c.Runtime.DownloadPrefetch > 4 {
		bad("runtime.download-prefetch", "must be within 0–4")
	}
	if c.Runtime.ChannelMaxMessages < 1 || c.Runtime.ChannelMaxMessages > 2_000_000_000 {
		bad("runtime.channel-max-messages", "must be within 1–2000000000")
	}
	if c.Runtime.PartBytes < 16<<20 || c.Runtime.PartBytes > 2000<<20 {
		bad("runtime.part-bytes", "must be within 16–2000 MiB")
	}
	if c.Runtime.ChunkBytes < 8<<20 || c.Runtime.ChunkBytes > 64<<20 || c.Runtime.ChunkBytes%(8<<20) != 0 {
		bad("runtime.chunk-bytes", "must be an 8 MiB multiple from 8 to 64 MiB")
	}
	if c.Runtime.DedupMinBytes < 0 || c.Runtime.DedupMinBytes > 1<<40 {
		bad("runtime.dedup-min-bytes", "must be within 0–1 TiB")
	}
	if c.Runtime.UploadConcurrency < 1 || c.Runtime.UploadConcurrency > 8 {
		bad("runtime.upload-concurrency", "must be within 1–8")
	}
	if c.Runtime.FolderSizeMinutes < 0 || c.Runtime.FolderSizeMinutes > 10080 {
		bad("runtime.folder-size-minutes", "must be within 0–10080")
	}
	if c.Runtime.TrashDays < 1 || c.Runtime.TrashDays > 365 {
		bad("runtime.trash-days", "must be within 1–365")
	}
	if c.Runtime.CaptionMode != "plain" && c.Runtime.CaptionMode != "encrypted" {
		bad("runtime.caption-mode", "must be plain or encrypted")
	}
	if c.Runtime.BackupHours < 0 || c.Runtime.BackupHours > 168 || c.Runtime.BackupKeep < 1 || c.Runtime.BackupKeep > 30 {
		bad("runtime.backup-hours", "must be within 0–168 with 1–30 retained copies")
	}
	if path := c.Kratos.ProxyPath(); path != "" {
		if !proxyPathPattern.MatchString(path) || slices.Contains([]string{"/api", "/webdav", "/s3", "/healthz", "/assets"}, path) {
			bad("kratos.public-url", "a path must be a single unused segment such as /_auth")
		}
	} else if c.Kratos.PublicURL != "" && !isHTTPURL(c.Kratos.PublicURL) {
		bad("kratos.public-url", "must be an http(s) URL or a path such as /_auth")
	}
	if c.Kratos.InternalURL != "" && !isHTTPURL(c.Kratos.InternalURL) {
		bad("kratos.internal-url", "must be an http(s) URL")
	}
	if c.Kratos.PortalSettingsURL != "" && !isHTTPURL(c.Kratos.PortalSettingsURL) {
		bad("kratos.portal-settings-url", "must be an http(s) URL")
	}
	if strings.TrimSpace(c.Kratos.AdminRole) == "" {
		bad("kratos.admin-role", "must not be empty")
	}
	return errors.Join(errs...)
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// Source reports the configuration layer that locked a setting, if any.
func (c *Config) Source(key string) string { return c.sources[key] }

// Locked returns the set of keys explicitly set by the config file or the
// environment. The returned map is a copy.
func (c *Config) Locked() map[string]bool {
	return maps.Clone(c.locked)
}
