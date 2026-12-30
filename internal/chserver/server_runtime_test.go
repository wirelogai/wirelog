//go:build runtimetest

package chserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/secret"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncBuffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func start(t *testing.T, cfg *Config) *Server {
	t.Helper()
	cfg.MemoryMB = 1024
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(t.TempDir(), "clickhouse")
	}
	s, err := Start(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(s.Kill)
	return s
}

func connect(t *testing.T, dsn string) driver.Conn {
	t.Helper()
	opts, err := clickhouse.ParseDSN(dsn)
	require.NoError(t, err)
	conn, err := clickhouse.Open(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestQueryUserCanOnlyReadTheWireLogDatabase(t *testing.T) {
	s := start(t, &Config{Bucket: &Bucket{URL: "http://127.0.0.1:1/b/", Region: "r", KeyID: "KEYIDSENTINEL", KeySecret: "SECRETSENTINEL"}})
	admin, query := connect(t, s.MainDSN()), connect(t, s.QueryDSN())
	ctx := t.Context()
	require.NoError(t, admin.Exec(ctx, "CREATE TABLE t (a UInt64) ENGINE = ReplacingMergeTree ORDER BY a"))
	require.NoError(t, admin.Exec(ctx, "INSERT INTO t SELECT number FROM numbers(10)"))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE other"))
	require.NoError(t, admin.Exec(ctx, "CREATE TABLE other.t (a UInt64) ENGINE = MergeTree ORDER BY a"))

	// Exactly how the query handler calls it, including the client's own deadline setting.
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	settings := clickhouse.Context(deadline, clickhouse.WithSettings(clickhouse.Settings{"max_execution_time": 30, "use_skip_indexes_if_final": 0}))
	var n uint64
	require.NoError(t, query.QueryRow(settings, "SELECT count() FROM t FINAL WHERE a >= {min:UInt64}", driver.NamedValue{Name: "min", Value: "5"}).Scan(&n))
	assert.EqualValues(t, 5, n)

	for _, denied := range []string{
		"SELECT * FROM other.t",
		"SELECT * FROM system.query_log", "SELECT * FROM system.named_collections", "SELECT * FROM system.users",
		"SELECT * FROM system.processes", "SELECT * FROM system.server_settings", "SELECT * FROM information_schema.tables",
		"SELECT file('/etc/passwd')", "SELECT * FROM file('/etc/passwd', 'LineAsString', 'a String')",
		"SELECT * FROM url('http://127.0.0.1:1/', 'LineAsString', 'a String')",
		"SELECT * FROM s3('http://127.0.0.1:1/b/x', 'LineAsString', 'a String')", "SELECT * FROM s3(wirelog_bucket)",
		"SELECT * FROM remote('127.0.0.1', 'system', 'one')", "SELECT * FROM cluster('default', 'system', 'one')",
		"SELECT * FROM mysql('127.0.0.1:1', 'a', 'b', 'c', 'd')", "SELECT * FROM postgresql('127.0.0.1:1', 'a', 'b', 'c', 'd')",
		"SELECT * FROM sqlite('/data/wirelog.db', 'projects')", "SELECT * FROM executable('x', 'CSV', 'a String')",
		"SELECT * FROM mongodb('127.0.0.1:1', 'a', 'b', 'c', 'd', 'x String')", "SELECT * FROM redis('127.0.0.1:1', 'k', 'k String')",
		"SELECT * FROM hdfs('hdfs://127.0.0.1:1/x', 'CSV', 'a String')", "SELECT * FROM jdbc('x', 'y', 'z')",
		"INSERT INTO t VALUES (99)", "INSERT INTO FUNCTION file('x.csv', 'CSV', 'a UInt64') SELECT 1",
		"DROP TABLE t", "ALTER TABLE t DELETE WHERE 1", "TRUNCATE TABLE t", "CREATE TABLE u (a Int8) ENGINE = Memory",
		"CREATE TEMPORARY TABLE u (a Int8)", "CREATE FUNCTION f AS x -> x", "CREATE USER u",
		"BACKUP DATABASE wirelog TO S3(wirelog_bucket, 'x')", "SYSTEM FLUSH LOGS", "SYSTEM SHUTDOWN", "KILL QUERY WHERE 1",
		"SET readonly = 0", "SET max_memory_usage = 0",
		"SELECT 1 SETTINGS max_memory_usage = 99999999999", "SELECT 1 SETTINGS max_execution_time = 6000",
		"SELECT 1 SETTINGS allow_introspection_functions = 1", "SELECT 1 SETTINGS readonly = 2",
	} {
		require.Error(t, query.Exec(ctx, denied), denied)
	}
	var still uint64
	require.NoError(t, admin.QueryRow(ctx, "SELECT count() FROM t").Scan(&still))
	assert.EqualValues(t, 10, still)
}

func TestQueriesTogetherHaveLimits(t *testing.T) {
	s := start(t, &Config{})
	query := connect(t, s.QueryDSN())
	ctx := t.Context()
	for sql, want := range map[string]string{
		"SELECT number FROM numbers(20001)":                                  "Limit for result exceeded",
		"SELECT repeat(toString(number % 10), 1000000) FROM numbers(40)":     "Limit for result exceeded",
		"SELECT length(groupArray(randomString(1000))) FROM numbers(900000)": "memory limit exceeded",
	} {
		rows, err := query.Query(ctx, sql)
		if err == nil {
			for rows.Next() {
			}
			err = errors.Join(rows.Err(), rows.Close())
		}
		require.ErrorContains(t, err, want, sql)
	}
	var user, one string
	require.NoError(t, query.QueryRow(ctx, "SELECT toString(getSetting('max_memory_usage_for_user')), toString(getSetting('max_memory_usage'))").Scan(&user, &one))
	assert.Equal(t, strconv.Itoa(1024*bytesPerMB/100*queriesMemoryPercent), user)
	assert.Less(t, one, user)

	opts, err := clickhouse.ParseDSN(s.QueryDSN())
	require.NoError(t, err)
	opts.MaxOpenConns = 20
	many, err := clickhouse.Open(opts)
	require.NoError(t, err)
	defer many.Close()
	var refused atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			queryErr := many.Exec(ctx, "SELECT sleep(2)")
			if queryErr != nil && strings.Contains(queryErr.Error(), "Too many simultaneous queries") {
				refused.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 4, refused.Load())

	limits, err := os.ReadFile("/proc/" + strconv.Itoa(s.cmd.Process.Pid) + "/limits")
	require.NoError(t, err)
	assert.Regexp(t, `Max core file size +0 `, string(limits))
}

// A group for nearly every row needs more memory than one query may use, also when
// the first column of the group is the one that the table is sorted by.
func TestLargeGroupsMoveToTheDisk(t *testing.T) {
	s := start(t, &Config{})
	admin, query := connect(t, s.MainDSN()), connect(t, s.QueryDSN())
	ctx := t.Context()
	require.NoError(t, admin.Exec(ctx, "CREATE TABLE t (project UInt8, kind String, id UInt64, user String) ENGINE = MergeTree ORDER BY (project, kind, id)"))
	require.NoError(t, admin.Exec(ctx, "INSERT INTO t SELECT 1, ['view', 'signup'][1 + number % 2], number, 'user-' || toString(cityHash64(number)) FROM numbers(5000000)"))
	for _, group := range []string{"kind, user", "project, user", "user"} {
		var groups, rows uint64
		err := query.QueryRow(ctx, "SELECT count(), sum(n) FROM (SELECT "+group+", count() AS n FROM t WHERE project = 1 GROUP BY "+group+")").Scan(&groups, &rows)
		require.NoError(t, err, group)
		assert.EqualValues(t, 5_000_000, groups, group)
		assert.EqualValues(t, 5_000_000, rows, group)
	}
}

// The insert needs about 700 of the 1024 MB, but allocates and frees far more.
func TestFreedMemoryDoesNotCountAgainstTheLimit(t *testing.T) {
	s := start(t, &Config{})
	conn := connect(t, s.MainDSN())
	sqlite, err := db.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "wirelog.db"))
	require.NoError(t, err)
	defer sqlite.Close()
	require.NoError(t, db.Migrate(t.Context(), sqlite, conn))
	// Its own tables only: the ones filled from it need memory as well.
	require.NoError(t, conn.Exec(t.Context(), "DROP TABLE sessions_agg_mv"))
	require.NoError(t, conn.Exec(t.Context(), "DROP TABLE events_by_user_mv"))
	require.NoError(t, conn.Exec(t.Context(), `INSERT INTO events (project_id, insert_id, event_type, user_id, device_id, session_id, time, _server_time, event_properties)
		SELECT generateUUIDv4(1), toString(generateUUIDv4()), ['view','signup','purchase'][1 + number % 3], 'user-' || toString(intDiv(number, 5) % 500000), 'device',
			'session-' || toString(intDiv(number, 5)), toDateTime64('2026-01-01 00:00:00', 3) + number * 2 AS at, at AS stored, map('url', '/' || toString(number % 1000))
		FROM numbers(1000000)
		SETTINGS max_threads = 1, max_block_size = 32768, min_insert_block_size_rows = 32768, min_insert_block_size_bytes = 33554432`))
}

// New ClickHouse versions change defaults. With these two, 26.8 made every small
// insert wait, and refused inserts for want of memory just after a start.
func TestDefaultsThatWireLogDependsOn(t *testing.T) {
	s := start(t, &Config{})
	conn := connect(t, s.MainDSN())
	for query, want := range map[string]string{
		"SELECT value FROM system.settings WHERE name = 'async_insert'":                                       "0",
		"SELECT value FROM system.settings WHERE name = 'max_insert_threads'":                                 "1",
		"SELECT value FROM system.server_settings WHERE name = 'memory_worker_rss_speculative_reserve_ratio'": "0",
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), query).Scan(&got))
		assert.Equal(t, want, got, query)
	}
}

func TestSecretsStayInPrivateFilesOutsideTheDataDirectory(t *testing.T) {
	var logs syncBuffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	redactor := secret.NewRedactor("KEYIDSENTINEL", "SECRETSENTINEL")
	s := start(t, &Config{Redactor: redactor, Bucket: &Bucket{URL: "http://127.0.0.1:1/b/", Region: "r", KeyID: "KEYIDSENTINEL", KeySecret: "SECRETSENTINEL"}})
	conn := connect(t, s.MainDSN())
	require.Error(t, conn.Exec(t.Context(), "BACKUP DATABASE wirelog TO S3(wirelog_bucket, 'x') SETTINGS backup_restore_s3_retry_attempts = 1"))
	// A mistake that puts a secret into a query must not reach the log either.
	require.Error(t, conn.Exec(t.Context(), "SELECT 'SECRETSENTINEL' FROM missing_table"))
	require.NoError(t, conn.Exec(t.Context(), "SYSTEM FLUSH LOGS"))

	var found uint64
	require.NoError(t, conn.QueryRow(t.Context(),
		"SELECT count() FROM system.query_log WHERE query LIKE '%BACKUP%' AND (query LIKE '%SENTINEL%' OR exception LIKE '%SENTINEL%')").Scan(&found))
	assert.Zero(t, found)

	private := 0
	require.NoError(t, filepath.WalkDir(s.runDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if filepath.Dir(path) == s.runDir {
			assert.Equal(t, fs.FileMode(0o600), info.Mode().Perm(), path)
			private++
		}
		return nil
	}))
	assert.Equal(t, 2, private)
	info, err := os.Stat(s.runDir)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm())

	require.NoError(t, filepath.WalkDir(filepath.Join(s.cmd.Dir, "metadata"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path)
		assert.NotContains(t, string(raw), "SENTINEL", path)
		return err
	}))
	link, err := os.Readlink(filepath.Join(s.cmd.Dir, preprocessedDir))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(link, s.runDir), "the merged config must not land on the volume")

	cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(s.cmd.Process.Pid) + "/cmdline")
	require.NoError(t, err)
	environ, err := os.ReadFile("/proc/" + strconv.Itoa(s.cmd.Process.Pid) + "/environ")
	require.NoError(t, err)
	assert.NotContains(t, string(cmdline)+string(environ), "SENTINEL")

	runDir := s.runDir
	require.NoError(t, s.Stop(t.Context()))
	assert.NoDirExists(t, runDir)
	assert.NotContains(t, logs.String(), "SENTINEL")
}

func TestListensOnLoopbackOnly(t *testing.T) {
	s := start(t, &Config{})
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(s.cmd.Process.Pid) + "/net/tcp")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(hostOf(t, s.MainDSN()))
	require.NoError(t, err)
	listening := 0
	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) > 3 && fields[3] == "0A" {
			listening++
		}
	}
	assert.Positive(t, listening)
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, a := range addrs {
		ip, ok := a.(*net.IPNet)
		if !ok || ip.IP.IsLoopback() || ip.IP.To4() == nil {
			continue
		}
		dialer := net.Dialer{Timeout: time.Second}
		conn, dialErr := dialer.DialContext(t.Context(), "tcp", net.JoinHostPort(ip.IP.String(), port))
		if dialErr == nil {
			_ = conn.Close()
		}
		require.Error(t, dialErr, "reachable on %s", ip.IP)
	}
}

func hostOf(t *testing.T, dsn string) string {
	t.Helper()
	opts, err := clickhouse.ParseDSN(dsn)
	require.NoError(t, err)
	return opts.Addr[0]
}

func TestUnexpectedExitIsReportedAndStopIsNot(t *testing.T) {
	s := start(t, &Config{})
	require.NoError(t, s.Err())
	require.NoError(t, s.cmd.Process.Signal(syscall.SIGKILL))
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("exit not noticed")
	}
	require.ErrorIs(t, s.Err(), ErrExited)

	again := start(t, &Config{})
	require.NoError(t, again.Stop(t.Context()))
	require.NoError(t, again.Err())
	assert.True(t, again.cmd.ProcessState.Success(), "a clean stop, not a kill")
}

func TestStartReportsABrokenServer(t *testing.T) {
	_, err := Start(t.Context(), &Config{Binary: "/bin/false", DataDir: t.TempDir(), MemoryMB: 1024})
	require.ErrorIs(t, err, ErrExited)
	_, err = Start(t.Context(), &Config{Binary: "/does/not/exist", DataDir: t.TempDir(), MemoryMB: 1024})
	require.Error(t, err)
	_, err = Start(t.Context(), &Config{DataDir: t.TempDir(), MemoryMB: minMemoryMB - 1})
	require.ErrorIs(t, err, errMemoryTooLow)
}

func TestUntrustedCertificateIsRejected(t *testing.T) {
	var reached atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusOK)
	})
	impostor := httptest.NewTLSServer(handler)
	defer impostor.Close()
	s := start(t, &Config{Bucket: &Bucket{URL: impostor.URL + "/bucket/", Region: "r", KeyID: "KEYIDSENTINEL", KeySecret: "SECRETSENTINEL"}})
	err := connect(t, s.MainDSN()).Exec(t.Context(), "BACKUP DATABASE wirelog TO S3(wirelog_bucket, 'x') SETTINGS backup_restore_s3_retry_attempts = 1")
	require.ErrorContains(t, err, "certificate")
	assert.False(t, reached.Load(), "a request, with its signature, reached the impostor")
}

// certificateFor returns a certificate that vouches for itself and for one name.
func certificateFor(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(name); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestCertificateMustBeForTheBucketsHost(t *testing.T) {
	for name, accepted := range map[string]bool{"127.0.0.1": true, "elsewhere.example": false} {
		t.Run(name, func(t *testing.T) {
			var reached atomic.Bool
			store := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached.Store(true)
				w.WriteHeader(http.StatusForbidden)
			}))
			certificate := certificateFor(t, name)
			store.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
			store.StartTLS()
			defer store.Close()

			// The server trusts the issuer either way, as it would a public one.
			dir := t.TempDir()
			ca := filepath.Join(dir, "ca.pem")
			require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600))
			binary := filepath.Join(dir, "clickhouse")
			require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nSSL_CERT_FILE="+ca+" exec clickhouse \"$@\"\n"), 0o700))
			s := start(t, &Config{Binary: binary, Bucket: &Bucket{URL: store.URL + "/bucket/", Region: "r", KeyID: "k", KeySecret: "s"}})
			require.Error(t, connect(t, s.MainDSN()).Exec(t.Context(), "BACKUP DATABASE wirelog TO S3(wirelog_bucket, 'x') SETTINGS backup_restore_s3_retry_attempts = 1"))
			assert.Equal(t, accepted, reached.Load())
		})
	}
}

func TestBucketCannotSendClickHouseElsewhere(t *testing.T) {
	var reached atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	defer other.Close()
	var asked atomic.Bool
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(true)
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer store.Close()
	s := start(t, &Config{Bucket: &Bucket{URL: store.URL + "/bucket/", Region: "r", KeyID: "k", KeySecret: "s"}})
	conn := connect(t, s.MainDSN())
	require.Error(t, conn.Exec(t.Context(), "BACKUP DATABASE wirelog TO S3(wirelog_bucket, 'x') SETTINGS backup_restore_s3_retry_attempts = 1"))
	assert.True(t, asked.Load())
	elsewhere := "SELECT a FROM url('" + other.URL + "', 'LineAsString', 'a String')"
	require.ErrorContains(t, conn.Exec(t.Context(), elsewhere), "not allowed")
	require.ErrorContains(t, connect(t, start(t, &Config{}).MainDSN()).Exec(t.Context(), elsewhere), "not allowed")
	assert.False(t, reached.Load())
}

// Two servers with the same relative path are not on the same disk.
func TestRuntimeDirBelongsToOneDisk(t *testing.T) {
	names := make(map[string]bool)
	for range 2 {
		t.Chdir(t.TempDir())
		name, err := runtimeDir("data")
		require.NoError(t, err)
		names[name] = true
	}
	assert.Len(t, names, 2)
}

// ClickHouse takes the default for merges from the host's memory. After a restore
// they left too little for the statements that finish it.
// Replaced parts go soon, and only after what took their place is on the disk.
func TestReplacedPartsAreNotKept(t *testing.T) {
	conn := connect(t, start(t, &Config{}).MainDSN())
	for name, want := range map[string]string{
		// Three syncs fit in, so one may take long. ClickHouse syncing each file itself
		// made a deletion take minutes.
		"old_parts_lifetime": strconv.Itoa(int((3 * syncEvery).Seconds())), "max_cleanup_delay_period": "5", "min_rows_to_fsync_after_merge": "0",
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT value FROM system.merge_tree_settings WHERE name = '"+name+"'").Scan(&got))
		assert.Equal(t, want, got, name)
	}
}

func TestLimitsFollowTheCap(t *testing.T) {
	conn := connect(t, start(t, &Config{}).MainDSN())
	for name, want := range map[string]int{
		"merges_mutations_memory_usage_soft_limit":                    1024 * bytesPerMB / 100 * mergesMemoryPercent,
		"max_temporary_data_on_disk_size":                             1024 * bytesPerMB * tempDiskShare,
		"concurrent_threads_soft_limit_num":                           16,
		"logger.async":                                                0,
		"mark_cache_size":                                             1024 * bytesPerMB / markCacheShare,
		"index_mark_cache_size":                                       1024 * bytesPerMB / markCacheShare / 2,
		"query_condition_cache_size":                                  1024 * bytesPerMB / conditionCacheShare,
		"compiled_expression_cache_size":                              1024 * bytesPerMB / compiledCacheShare,
		"max_thread_pool_free_size":                                   16,
		"io_thread_pool_queue_size":                                   256,
		"format_parsing_thread_pool_queue_size":                       100,
		"prefixes_deserialization_thread_pool_thread_pool_queue_size": 100,
		"max_iceberg_manifest_decode_thread_pool_size":                16,
		"iceberg_manifest_decode_thread_pool_queue_size":              16,
		"ai_function_max_thread_pool_size":                            16,
		"ai_function_thread_pool_queue_size":                          16,
		"max_active_parts_loading_thread_pool_size":                   4,
		"max_outdated_parts_loading_thread_pool_size":                 2,
		"max_parts_cleaning_thread_pool_size":                         4,
		"async_insert_threads":                                        0,
		"background_schedule_pool_initial_size":                       1,
		"background_streaming_schedule_pool_size":                     2,
		"jemalloc_enable_background_threads":                          0,
		"jemalloc_merge_tree_arenas":                                  0,
		"use_separate_cache_arena":                                    0,
		"cgroups_memory_usage_observer_wait_time":                     0,
		"global_profiler_cpu_time_period_ns":                          0,
		"global_profiler_real_time_period_ns":                         0,
		"background_pool_size":                                        2,
		"background_merges_mutations_concurrency_ratio":               2,
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT value FROM system.server_settings WHERE name = '"+name+"'").Scan(&got))
		assert.Equal(t, strconv.Itoa(want), got, name)
	}
	for name, want := range map[string]string{
		"vertical_merge_algorithm_min_rows_to_activate":    "1",
		"vertical_merge_algorithm_min_columns_to_activate": "1",
		"max_compress_block_size":                          strconv.Itoa(256 << 10),
		"merge_max_block_size":                             "4096",
		"merge_max_block_size_bytes":                       strconv.Itoa(2 << 20),
		"max_merge_delayed_streams_for_parallel_write":     "8",
		"max_parts_to_merge_at_once":                       "10",
		"parts_to_delay_insert":                            "300",
		"parts_to_throw_insert":                            "600",
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT value FROM system.merge_tree_settings WHERE name = '"+name+"'").Scan(&got))
		assert.Equal(t, want, got, name)
	}
	for name, want := range map[string]string{
		"max_block_size":              "16384",
		"min_insert_block_size_rows":  "16384",
		"min_insert_block_size_bytes": strconv.Itoa(16 << 20),
		"max_insert_block_size":       "16384",
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT value FROM system.settings WHERE name = '"+name+"'").Scan(&got))
		assert.Equal(t, want, got, name)
	}
}

func TestSmallMemoryCapLimitsMergesAndAllowsMutations(t *testing.T) {
	s, err := Start(t.Context(), &Config{DataDir: filepath.Join(t.TempDir(), "clickhouse"), MemoryMB: 512})
	require.NoError(t, err)
	t.Cleanup(s.Kill)
	conn := connect(t, s.MainDSN())

	for name, want := range map[string]string{
		"background_pool_size":                          "1",
		"background_merges_mutations_concurrency_ratio": "1",
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT value FROM system.server_settings WHERE name = '"+name+"'").Scan(&got))
		assert.Equal(t, want, got, name)
	}
	for name, want := range map[string]string{
		"number_of_free_entries_in_pool_to_execute_mutation": "0",
		"max_compress_block_size":                            strconv.Itoa(128 << 10),
		"merge_max_block_size":                               "512",
		"merge_max_block_size_bytes":                         strconv.Itoa(512 << 10),
		"max_merge_delayed_streams_for_parallel_write":       "2",
		"max_parts_to_merge_at_once":                         "6",
		"parts_to_delay_insert":                              "150",
		"parts_to_throw_insert":                              "300",
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT value FROM system.merge_tree_settings WHERE name = '"+name+"'").Scan(&got))
		assert.Equal(t, want, got, name)
	}
	for name, want := range map[string]string{
		"max_block_size":              "8192",
		"min_insert_block_size_rows":  "8192",
		"min_insert_block_size_bytes": strconv.Itoa(8 << 20),
		"max_insert_block_size":       "8192",
	} {
		var got string
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT value FROM system.settings WHERE name = '"+name+"'").Scan(&got))
		assert.Equal(t, want, got, name)
	}

	// Migrations apply sessions_agg's merge cap cleanly and leave all expected tables/views intact.
	sqlite, err := db.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "wirelog.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })
	require.NoError(t, db.Migrate(t.Context(), sqlite, conn))
	require.NoError(t, db.CheckComplete(t.Context(), sqlite, conn))
	var engineFull string
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT engine_full FROM system.tables WHERE database = currentDatabase() AND name = 'sessions_agg'").Scan(&engineFull))
	assert.Contains(t, engineFull, "max_parts_to_merge_at_once = 3")

	// Mutations must still execute when the merge pool has a single slot.
	require.NoError(t, conn.Exec(t.Context(), "CREATE TABLE m (id UInt64) ENGINE = MergeTree ORDER BY id"))
	require.NoError(t, conn.Exec(t.Context(), "INSERT INTO m VALUES (1), (2)"))
	require.NoError(t, conn.Exec(t.Context(), "DELETE FROM m WHERE id = 1"))
	var left uint64
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT count() FROM m").Scan(&left))
	assert.EqualValues(t, 1, left)
}

// A killed server leaves its config, which holds the bucket's secret.
func TestStartRemovesTheConfigOfAKilledServer(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "clickhouse")
	left, err := runtimeDir(dataDir)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(left, 0o700))
	config := filepath.Join(left, "old.xml")
	require.NoError(t, os.WriteFile(config, []byte("SECRETSENTINEL"), 0o600))
	s := start(t, &Config{DataDir: dataDir})
	assert.Equal(t, left, s.runDir, "the next start must find it again")
	assert.NoFileExists(t, config)
}
