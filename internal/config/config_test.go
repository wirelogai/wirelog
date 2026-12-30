package config

import (
	"maps"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"wirelog/internal/backup"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPassword = "a long enough password"

// isolate starts a test from an empty environment and a directory without .env.
func isolate(t *testing.T, env map[string]string) {
	t.Helper()
	t.Chdir(t.TempDir())
	for _, name := range []string{
		"WIRELOG_ADMIN_PASSWORD", "WIRELOG_ADMIN_PASSWORD_FILE", "WIRELOG_DATA_DIR", "WIRELOG_TRUSTED_PROXIES",
		"HOST", "PORT", "WIRELOG_EVENTS_PORT", "WIRELOG_VISITOR_LOCATION", "CLICKHOUSE_URL", "BUFFER_MAX_SIZE", "BUFFER_FLUSH_MS", "WIRELOG_CLICKHOUSE_MEMORY_MB",
		"WIRELOG_BACKUP_INTERVAL", "WIRELOG_BACKUP_RETAIN_DAYS", "WIRELOG_BUCKET_URL", "WIRELOG_BUCKET_REGION",
		"WIRELOG_BUCKET_KEY_ID", "WIRELOG_BUCKET_KEY_ID_FILE", "WIRELOG_BUCKET_SECRET", "WIRELOG_BUCKET_SECRET_FILE",
	} {
		t.Setenv(name, env[name])
	}
}

func TestLoad_Defaults(t *testing.T) {
	isolate(t, map[string]string{"WIRELOG_ADMIN_PASSWORD": testPassword})
	cfg, err := Load()
	require.NoError(t, err)

	assert.Equal(t, "/data", cfg.DataDir)
	assert.Equal(t, 3000, cfg.Port)
	assert.Equal(t, 3001, cfg.EventsPort)
	assert.False(t, cfg.CloudflareLocation)
	assert.False(t, cfg.TrustPrivatePeers)
	assert.Equal(t, 1000, cfg.BufferMaxSize)
	assert.Equal(t, 1000, cfg.BufferFlushMs)
	assert.Empty(t, cfg.ClickHouseURL)
	assert.Nil(t, cfg.Bucket)
	assert.Equal(t, 2048, cfg.ClickHouseMemoryMB)
	assert.Equal(t, 6*time.Hour, cfg.BackupInterval)
	assert.Equal(t, 30*24*time.Hour, cfg.BackupRetain)
	require.Len(t, cfg.TrustedProxies, 2)
	for _, proxy := range cfg.TrustedProxies {
		assert.True(t, proxy.IP.IsLoopback(), "only loopback is trusted by default")
		assert.False(t, proxy.Contains(net.ParseIP("172.17.0.1")))
	}
}

func TestLoad_PublicAccess(t *testing.T) {
	isolate(t, map[string]string{
		"WIRELOG_ADMIN_PASSWORD": testPassword, "WIRELOG_EVENTS_PORT": "0",
		"WIRELOG_VISITOR_LOCATION": "cloudflare", "WIRELOG_TRUSTED_PROXIES": "private, 203.0.113.0/24",
	})
	cfg, err := Load()
	require.NoError(t, err)
	assert.Zero(t, cfg.EventsPort)
	assert.True(t, cfg.CloudflareLocation)
	assert.True(t, cfg.TrustPrivatePeers)
	require.Len(t, cfg.TrustedProxies, 1)
	assert.Equal(t, "203.0.113.0/24", cfg.TrustedProxies[0].String())

	isolate(t, map[string]string{
		"WIRELOG_ADMIN_PASSWORD": testPassword, "PORT": "3001",
		"WIRELOG_VISITOR_LOCATION": "yes", "WIRELOG_TRUSTED_PROXIES": "privat",
	})
	_, err = Load()
	require.ErrorIs(t, err, ErrInvalid)
	for _, name := range []string{"WIRELOG_EVENTS_PORT", "WIRELOG_VISITOR_LOCATION", "WIRELOG_TRUSTED_PROXIES"} {
		require.ErrorContains(t, err, name)
	}
}

func TestLoad_ReadsSettings(t *testing.T) {
	isolate(t, map[string]string{
		"WIRELOG_ADMIN_PASSWORD":  testPassword,
		"WIRELOG_DATA_DIR":        "/tmp/wirelog",
		"WIRELOG_TRUSTED_PROXIES": "10.0.0.0/8",
		"HOST":                    "127.0.0.1",
		"PORT":                    "4321",
		"CLICKHOUSE_URL":          "clickhouse://ch.example/default",
		"BUFFER_MAX_SIZE":         "77",
		"BUFFER_FLUSH_MS":         "88",
	})
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, testPassword, cfg.AdminPassword)
	assert.Equal(t, "/tmp/wirelog", cfg.DataDir)
	assert.Equal(t, "10.0.0.0/8", cfg.TrustedProxies[0].String())
	assert.Equal(t, "127.0.0.1", cfg.Host)
	assert.Equal(t, 4321, cfg.Port)
	assert.Equal(t, "clickhouse://ch.example/default", cfg.ClickHouseURL)
	assert.Equal(t, 77, cfg.BufferMaxSize)
	assert.Equal(t, 88, cfg.BufferFlushMs)
}

func withBucket(changes map[string]string) map[string]string {
	env := map[string]string{
		"WIRELOG_ADMIN_PASSWORD": testPassword, "WIRELOG_BUCKET_URL": "https://host/bucket",
		"WIRELOG_BUCKET_KEY_ID": "KEYSENTINEL", "WIRELOG_BUCKET_SECRET": "SECRETSENTINEL",
	}
	maps.Copy(env, changes)
	return env
}

func TestLoad_Bucket(t *testing.T) {
	isolate(t, withBucket(map[string]string{"WIRELOG_BACKUP_INTERVAL": "12h"}))
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, &backup.BucketConfig{
		URL: "https://host/bucket/", KeyID: "KEYSENTINEL", KeySecret: "SECRETSENTINEL", Region: "auto",
	}, cfg.Bucket)
	assert.Equal(t, 12*time.Hour, cfg.BackupInterval)
	assert.ElementsMatch(t, []string{testPassword, "KEYSENTINEL", "SECRETSENTINEL"}, cfg.Secrets())
}

func TestLoad_SecretFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "password")
	require.NoError(t, os.WriteFile(path, []byte(testPassword+"\n"), 0o600))
	isolate(t, map[string]string{"WIRELOG_ADMIN_PASSWORD_FILE": path})
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, testPassword, cfg.AdminPassword)
}

func TestLoad_LongestRetention(t *testing.T) {
	isolate(t, withBucket(map[string]string{"WIRELOG_BACKUP_RETAIN_DAYS": "36500"}))
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 36_500*24*time.Hour, cfg.BackupRetain)
}

func TestLoad_Problems(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		want string
	}{
		"no password":            {nil, "WIRELOG_ADMIN_PASSWORD is required"},
		"short password":         {map[string]string{"WIRELOG_ADMIN_PASSWORD": "elevenchars"}, "at least 12 characters"},
		"password twice":         {map[string]string{"WIRELOG_ADMIN_PASSWORD": testPassword, "WIRELOG_ADMIN_PASSWORD_FILE": "x"}, "not both"},
		"missing file":           {map[string]string{"WIRELOG_ADMIN_PASSWORD_FILE": "missing"}, "WIRELOG_ADMIN_PASSWORD_FILE"},
		"bad proxies":            {map[string]string{"WIRELOG_ADMIN_PASSWORD": testPassword, "WIRELOG_TRUSTED_PROXIES": "nope"}, "WIRELOG_TRUSTED_PROXIES"},
		"bad port":               {map[string]string{"WIRELOG_ADMIN_PASSWORD": testPassword, "PORT": "http"}, "PORT must be a number from 1 to 65535"},
		"negative buffering":     {map[string]string{"WIRELOG_ADMIN_PASSWORD": testPassword, "BUFFER_FLUSH_MS": "-1"}, "BUFFER_FLUSH_MS"},
		"no bucket URL":          {withBucket(map[string]string{"WIRELOG_BUCKET_URL": ""}), "must be set together"},
		"no bucket key ID":       {withBucket(map[string]string{"WIRELOG_BUCKET_KEY_ID": ""}), "must be set together"},
		"no bucket secret":       {withBucket(map[string]string{"WIRELOG_BUCKET_SECRET": ""}), "must be set together"},
		"bad bucket URL":         {withBucket(map[string]string{"WIRELOG_BUCKET_URL": "https://KEYSENTINEL:x@host/bucket"}), "WIRELOG_BUCKET_URL must look like"},
		"dev server":             {withBucket(map[string]string{"CLICKHOUSE_URL": "clickhouse://localhost/default"}), "unset CLICKHOUSE_URL"},
		"interval too short":     {withBucket(map[string]string{"WIRELOG_BACKUP_INTERVAL": "1ms"}), "WIRELOG_BACKUP_INTERVAL"},
		"interval too long":      {withBucket(map[string]string{"WIRELOG_BACKUP_INTERVAL": "9999h"}), "WIRELOG_BACKUP_INTERVAL"},
		"interval in words":      {withBucket(map[string]string{"WIRELOG_BACKUP_INTERVAL": "daily"}), "WIRELOG_BACKUP_INTERVAL"},
		"zero retention":         {withBucket(map[string]string{"WIRELOG_BACKUP_RETAIN_DAYS": "0"}), "WIRELOG_BACKUP_RETAIN_DAYS"},
		"overflowing retention":  {withBucket(map[string]string{"WIRELOG_BACKUP_RETAIN_DAYS": "110000"}), "WIRELOG_BACKUP_RETAIN_DAYS must be a number from 1 to 36500"},
		"overflowing memory":     {withBucket(map[string]string{"WIRELOG_CLICKHOUSE_MEMORY_MB": "9000000000000"}), "WIRELOG_CLICKHOUSE_MEMORY_MB"},
		"overflowing flush time": {withBucket(map[string]string{"BUFFER_FLUSH_MS": "9300000000000"}), "BUFFER_FLUSH_MS"},
		"huge batches":           {withBucket(map[string]string{"BUFFER_MAX_SIZE": "9000000000000"}), "BUFFER_MAX_SIZE"},
		"too many backups":       {withBucket(map[string]string{"WIRELOG_BACKUP_RETAIN_DAYS": "700", "WIRELOG_BACKUP_INTERVAL": "5m"}), "more than 200000 backups"},
		"memory with a unit":     {withBucket(map[string]string{"WIRELOG_CLICKHOUSE_MEMORY_MB": "2GB"}), "WIRELOG_CLICKHOUSE_MEMORY_MB"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			isolate(t, tc.env)
			_, err := Load()
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), testPassword)
			assert.NotContains(t, err.Error(), "SENTINEL")
		})
	}
}
