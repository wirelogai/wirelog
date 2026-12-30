// Package config loads the server's settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"wirelog/internal/backup"
	"wirelog/internal/middleware"
	"wirelog/internal/secret"

	"github.com/joho/godotenv"
)

// Config holds the server's settings.
type Config struct {
	// AdminPassword signs the administrator in.
	AdminPassword string
	// DataDir holds everything WireLog stores.
	DataDir string
	Host    string
	// ClickHouseURL points at a separate ClickHouse server, for development and
	// tests. It replaces the built-in one, and with it backups.
	ClickHouseURL string
	// Bucket holds the backups; nil turns them off.
	Bucket *backup.BucketConfig
	// TrustedProxies are the peers whose X-Forwarded-* headers are believed.
	TrustedProxies []*net.IPNet
	BackupInterval time.Duration
	BackupRetain   time.Duration
	Port           int
	// EventsPort serves only what visitors' browsers need; 0 turns it off.
	EventsPort    int
	BufferMaxSize int
	BufferFlushMs int
	// ClickHouseMemoryMB caps the built-in ClickHouse.
	ClickHouseMemoryMB int
	// CloudflareLocation says that Cloudflare is in front, so its headers tell where visitors are.
	CloudflareLocation bool
	// TrustPrivatePeers believes the same headers from every peer with a private address.
	TrustPrivatePeers bool
}

// Secrets lists everything that must never reach a log.
func (c *Config) Secrets() []string {
	secrets := []string{c.AdminPassword}
	if c.Bucket != nil {
		secrets = append(secrets, c.Bucket.KeyID, c.Bucket.KeySecret)
	}
	return secrets
}

// ErrInvalid is returned when settings are missing or wrong.
var ErrInvalid = errors.New("configuration invalid")

const (
	minPasswordLen        = 12
	defaultPort           = 3000
	defaultEventsPort     = 3001
	defaultBufferSize     = 1000
	defaultBufferFlushMs  = 1000
	defaultTrustedProxies = "127.0.0.0/8,::1/128"
	defaultMemoryMB       = 2048
	defaultRetainDays     = 30
	defaultBackupInterval = 6 * time.Hour
	minBackupInterval     = 5 * time.Minute
	maxBackupInterval     = 7 * day
	day                   = 24 * time.Hour

	// Far beyond any use, and far below where a duration or a size overflows.
	maxPort          = 65_535
	maxBufferSize    = 1_000_000
	maxBufferFlushMs = 3_600_000
	maxMemoryMB      = 16 << 20
	maxRetainDays    = 36_500
)

// Load reads and checks the settings, including those in a .env file if there is one.
// The error lists every problem. The settings are returned with it, so that the
// caller can keep their secrets out of what it prints.
func Load() (*Config, error) {
	_ = godotenv.Load() //nolint:errcheck // the .env file is optional

	var l loader
	c := &Config{
		AdminPassword: l.secret("WIRELOG_ADMIN_PASSWORD"),
		DataDir:       l.str("WIRELOG_DATA_DIR", "/data"),
		Host:          l.str("HOST", "0.0.0.0"),
		ClickHouseURL: l.str("CLICKHOUSE_URL", ""),
		Port:          l.number("PORT", defaultPort, maxPort),
		BufferMaxSize: l.number("BUFFER_MAX_SIZE", defaultBufferSize, maxBufferSize),
		BufferFlushMs: l.number("BUFFER_FLUSH_MS", defaultBufferFlushMs, maxBufferFlushMs),

		Bucket:             l.bucket(),
		BackupInterval:     l.backupInterval(),
		BackupRetain:       time.Duration(l.number("WIRELOG_BACKUP_RETAIN_DAYS", defaultRetainDays, maxRetainDays)) * day,
		ClickHouseMemoryMB: l.number("WIRELOG_CLICKHOUSE_MEMORY_MB", defaultMemoryMB, maxMemoryMB),
		EventsPort:         l.eventsPort(),
		CloudflareLocation: l.cloudflareLocation(),
	}
	if c.EventsPort == c.Port {
		l.problemf("PORT and WIRELOG_EVENTS_PORT must differ")
	}
	if c.Bucket != nil && c.ClickHouseURL != "" {
		l.problemf("backups need the built-in ClickHouse: unset CLICKHOUSE_URL or the WIRELOG_BUCKET_ settings")
	}
	if c.BackupRetain/c.BackupInterval > backup.MaxKept {
		l.problemf("WIRELOG_BACKUP_RETAIN_DAYS and WIRELOG_BACKUP_INTERVAL would keep more than %d backups: shorten the first or lengthen the second", backup.MaxKept)
	}
	if len(c.AdminPassword) < minPasswordLen {
		l.problemf("WIRELOG_ADMIN_PASSWORD is required and must have at least %d characters", minPasswordLen)
	}
	c.TrustedProxies, c.TrustPrivatePeers = l.trustedProxies()

	if len(l.problems) > 0 {
		return c, fmt.Errorf("%w: %s", ErrInvalid, strings.Join(l.problems, "; "))
	}
	return c, nil
}

// loader reads settings and collects what is wrong with them.
type loader struct{ problems []string }

func (l *loader) problemf(format string, args ...any) {
	l.problems = append(l.problems, fmt.Sprintf(format, args...))
}

func (*loader) str(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func (l *loader) number(name string, fallback, limit int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > limit {
		l.problemf("%s must be a number from 1 to %d", name, limit)
		return fallback
	}
	return n
}

func (l *loader) eventsPort() int {
	const name = "WIRELOG_EVENTS_PORT"
	if os.Getenv(name) == "0" {
		return 0
	}
	return l.number(name, defaultEventsPort, maxPort)
}

func (l *loader) cloudflareLocation() bool {
	const name = "WIRELOG_VISITOR_LOCATION"
	switch os.Getenv(name) {
	case "":
		return false
	case "cloudflare":
		return true
	default:
		l.problemf("%s must be cloudflare, or empty", name)
		return false
	}
}

// trustedProxies reads a list of networks, and whether the word "private" is in it.
func (l *loader) trustedProxies() ([]*net.IPNet, bool) {
	const name = "WIRELOG_TRUSTED_PROXIES"
	parts := strings.Split(l.str(name, defaultTrustedProxies), ",")
	networks := slices.DeleteFunc(slices.Clone(parts), func(part string) bool { return strings.TrimSpace(part) == "private" })
	proxies, err := middleware.ParseCIDRs(strings.Join(networks, ","))
	if err != nil {
		l.problemf("%s: %v", name, err)
	}
	return proxies, len(networks) < len(parts)
}

// secret reads name, or the file that name_FILE points to.
func (l *loader) secret(name string) string {
	value, err := secret.Env(name)
	if err != nil {
		l.problemf("%v", err)
	}
	return value
}

func (l *loader) bucket() *backup.BucketConfig {
	b := &backup.BucketConfig{
		URL:       os.Getenv("WIRELOG_BUCKET_URL"),
		KeyID:     l.secret("WIRELOG_BUCKET_KEY_ID"),
		KeySecret: l.secret("WIRELOG_BUCKET_SECRET"),
		Region:    l.str("WIRELOG_BUCKET_REGION", "auto"),
	}
	if b.URL == "" && b.KeyID == "" && b.KeySecret == "" {
		return nil
	}
	if b.URL == "" || b.KeyID == "" || b.KeySecret == "" {
		l.problemf("WIRELOG_BUCKET_URL, WIRELOG_BUCKET_KEY_ID and WIRELOG_BUCKET_SECRET must be set together, or not at all")
		return b
	}
	checked, err := backup.CheckBucketURL(b.URL)
	if err != nil {
		l.problemf("%v", err)
		return b
	}
	b.URL = checked
	return b
}

func (l *loader) backupInterval() time.Duration {
	const name = "WIRELOG_BACKUP_INTERVAL"
	raw := os.Getenv(name)
	if raw == "" {
		return defaultBackupInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < minBackupInterval || d > maxBackupInterval {
		l.problemf("%s must be a duration from %s to %s, such as 6h", name, minBackupInterval, maxBackupInterval)
		return defaultBackupInterval
	}
	return d
}
