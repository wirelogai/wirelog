package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClickHouseOptionsDefaults(t *testing.T) {
	t.Parallel()

	opts, err := clickHouseOptions("clickhouse://127.0.0.1:9000/wirelog")
	require.NoError(t, err)
	assert.Equal(t, clickHouseMaxIdleConns, opts.MaxIdleConns)
	assert.Equal(t, clickHouseMaxOpenConns, opts.MaxOpenConns)
	assert.Equal(t, clickHouseConnMaxLifetime, opts.ConnMaxLifetime)
	assert.True(t, opts.FreeBufOnConnRelease)

	custom, err := clickHouseOptions("clickhouse://127.0.0.1:9000/wirelog?max_idle_conns=4&max_open_conns=12&conn_max_lifetime=2m")
	require.NoError(t, err)
	assert.Equal(t, 4, custom.MaxIdleConns)
	assert.Equal(t, 12, custom.MaxOpenConns)
	assert.Equal(t, 2*time.Minute, custom.ConnMaxLifetime)
	assert.True(t, custom.FreeBufOnConnRelease)
}

func TestOpenSQLiteCacheSize(t *testing.T) {
	t.Parallel()

	database, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "wirelog.db"))
	require.NoError(t, err)
	defer func() { _ = database.Close() }()

	var cacheSize int
	err = database.QueryRowContext(t.Context(), "PRAGMA cache_size").Scan(&cacheSize)
	require.NoError(t, err)
	assert.Equal(t, -512, cacheSize)
}
