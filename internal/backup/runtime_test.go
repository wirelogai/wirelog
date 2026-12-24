//go:build runtimetest

package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wirelog/internal/backup/backuptest"
	"wirelog/internal/chserver"
	"wirelog/internal/gate"
	"wirelog/internal/instance"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bucketConfig(t *testing.T) *BucketConfig {
	t.Helper()
	return &BucketConfig{
		// Its own prefix each time, so that -count does not find the last run's claim.
		URL: backuptest.URL(t) + strings.ToLower(t.Name()+"-"+rand.Text()) + "/", KeyID: backuptest.Key, KeySecret: backuptest.Secret, Region: backuptest.Region,
	}
}

func newTestBucket(t *testing.T, cfg *BucketConfig) *Bucket {
	t.Helper()
	b, err := NewBucket(cfg)
	require.NoError(t, err)
	return b
}

func openDir(t *testing.T) *instance.Dir {
	t.Helper()
	d, err := instance.Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// node is one container's worth of WireLog, without the HTTP side.
type node struct {
	// recorded are the erasures the last restore got from the bucket.
	recorded map[string][]byte
	ch       driver.Conn
	flushErr error
	dir      *instance.Dir
	session  *Session
	db       *sql.DB
	server   *chserver.Server
	gate     *gate.Gate
	pending  pendingErasures
	erased   []time.Time
}

func newNode(t *testing.T, cfg *BucketConfig, timing Timing) *node {
	t.Helper()
	n := &node{dir: openDir(t), gate: gate.New()}
	n.session = NewSession(newTestBucket(t, cfg), n.dir, timing)
	server, err := chserver.Start(t.Context(), &chserver.Config{
		DataDir: n.dir.ClickHousePath(), MemoryMB: 1024,
		Bucket: &chserver.Bucket{URL: cfg.URL, Region: cfg.Region, KeyID: cfg.KeyID, KeySecret: cfg.KeySecret},
	})
	require.NoError(t, err)
	t.Cleanup(server.Kill)
	n.server = server
	opts, err := clickhouse.ParseDSN(server.MainDSN())
	require.NoError(t, err)
	n.ch, err = clickhouse.Open(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.ch.Close() })
	return n
}

func openSQLite(_ context.Context, path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
}

// fresh makes the node a new live instance with a small schema shaped like the
// real one: a table, a copy, and an aggregate fed by views.
func fresh(t *testing.T, cfg *BucketConfig, timing Timing) *node {
	t.Helper()
	n := newNode(t, cfg, timing)
	ctx := t.Context()
	decision, err := n.session.Enter(ctx)
	require.NoError(t, err)
	require.Equal(t, instance.Fresh, decision.Action, decision.Reason)
	require.NoError(t, n.session.Claim(ctx, "I"))
	require.NoError(t, n.dir.Create("I"))
	require.NoError(t, n.dir.PrepareTemp())
	n.db, err = openSQLite(ctx, n.dir.SQLitePath())
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.db.Close() })
	_, err = n.db.ExecContext(ctx, "CREATE TABLE projects (id INTEGER PRIMARY KEY, note TEXT); INSERT INTO projects VALUES (1, 'one')")
	require.NoError(t, err)
	require.NoError(t, createTables(ctx, n.ch))
	return n
}

func createTables(ctx context.Context, ch driver.Conn) error {
	for _, q := range []string{
		"CREATE TABLE events (id UInt64, v UInt64, s String) ENGINE = ReplacingMergeTree(v) ORDER BY id",
		"CREATE TABLE events_by_user (id UInt64, v UInt64, s String) ENGINE = ReplacingMergeTree(v) ORDER BY id",
		"CREATE TABLE sessions_agg (k UInt64, n SimpleAggregateFunction(sum, UInt64), u AggregateFunction(argMin, String, UInt64)) ENGINE = AggregatingMergeTree ORDER BY k",
		"CREATE MATERIALIZED VIEW mv1 TO events_by_user AS SELECT * FROM events",
		"CREATE MATERIALIZED VIEW mv2 TO sessions_agg AS SELECT id % 100 AS k, sumSimpleState(toUInt64(1)) AS n, argMinState(s, id) AS u FROM events GROUP BY k",
	} {
		err := ch.Exec(ctx, q)
		if err != nil {
			return err
		}
	}
	return nil
}

func (n *node) insert(ctx context.Context, t *testing.T, from, count int) {
	t.Helper()
	leave, err := n.gate.Insert(ctx)
	require.NoError(t, err)
	defer leave()
	require.NoError(t, n.ch.Exec(ctx, fmt.Sprintf("INSERT INTO events SELECT number + %d, 1, randomPrintableASCII(50) FROM numbers(%d)", from, count)))
}

func (n *node) source() *Source {
	return &Source{DB: n.db, CH: n.ch, Flush: func(context.Context) error { return n.flushErr }, Erasures: &n.pending}
}

// pendingErasures stands in for the application's table.
type pendingErasures struct {
	bodies map[string][]byte
	mu     sync.Mutex
}

func (p *pendingErasures) PendingBucketErasures(context.Context) (map[string][]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.bodies), nil
}

func (p *pendingErasures) MarkErasureStored(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.bodies, id)
	return nil
}

func (p *pendingErasures) add(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bodies == nil {
		p.bodies = make(map[string][]byte)
	}
	p.bodies[id] = []byte(id)
}

func (n *node) manager(change ...func(*Options)) *Manager {
	opts := &Options{
		Session: n.session, Dir: n.dir, Gate: n.gate,
		Version: "test", Interval: time.Hour, Retain: 30 * day, Connected: true,
	}
	for _, c := range change {
		c(opts)
	}
	m := NewManager(opts)
	m.source, m.events = n.source(), &eventStore{conn: n.ch, maxHold: maxHold}
	m.tracker.connected = opts.Connected
	return m
}

// content describes everything in ClickHouse as a query sees it. Physical row
// counts are compared by the restore itself, before merges resume.
func (n *node) content(t *testing.T) string {
	t.Helper()
	var out string
	require.NoError(t, n.ch.QueryRow(t.Context(), `SELECT toString((
		(SELECT (count(), groupBitXor(cityHash64(*))) FROM events FINAL),
		(SELECT (count(), groupBitXor(cityHash64(*))) FROM events_by_user FINAL),
		(SELECT (count(), sum(c), groupBitXor(cityHash64(k, c, first))) FROM (SELECT k, sum(n) AS c, argMinMerge(u) AS first FROM sessions_agg GROUP BY k))))`).Scan(&out))
	return out
}

type testSchema struct{ *node }

func (testSchema) Create(ctx context.Context, ch driver.Conn, _ func(string) error) error {
	return createTables(ctx, ch)
}

func (n testSchema) Repair(_ context.Context, _ string, _ driver.Conn, since time.Time, recorded map[string][]byte) error {
	n.recorded = recorded
	n.erased = append(n.erased, since)
	return nil
}

func (n *node) restore(t *testing.T) error {
	t.Helper()
	ctx := t.Context()
	decision, err := n.session.Enter(ctx)
	require.NoError(t, err)
	require.Equal(t, instance.Restore, decision.Action, decision.Reason)
	m, err := n.session.Newest(ctx)
	if err != nil {
		return err
	}
	// The server already runs in this directory, so only the marker is new here.
	return n.session.Restore(ctx, m, n.ch, testSchema{n}, nil)
}

func TestRestoreFromFullAndDifferential(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 20000)
	a.insert(t.Context(), t, 10000, 20000) // replaces half of the first insert once merged
	m := a.manager()
	first, err := m.backup(t.Context())
	require.NoError(t, err)
	assert.Equal(t, Full, first.Kind)
	assert.EqualValues(t, 40000, first.Tables["events"])
	want := a.content(t)
	a.session.Release(t.Context())

	b := newNodeForRestore(t, cfg)
	require.NoError(t, b.restore(t))
	assert.Equal(t, want, b.content(t))
	require.Len(t, b.erased, 1)
	began, err := idTime(first.ID) // in whole seconds, and a little before StartedAt
	require.NoError(t, err)
	assert.Equal(t, began.Add(-repeatMargin), b.erased[0].UTC())
	assert.Equal(t, []string{first.ID}, b.dir.View().Known)
	b.session.Release(t.Context())

	// The first disk is stale now, although the second made no backup yet.
	decision, err := a.session.Enter(t.Context())
	require.NoError(t, err)
	assert.Equal(t, instance.Refuse, decision.Action)
	assert.Contains(t, decision.Reason, "took over")

	decision, err = b.session.Enter(t.Context())
	require.NoError(t, err)
	assert.Equal(t, instance.Start, decision.Action, decision.Reason)
	b.db, err = openSQLite(t.Context(), b.dir.SQLitePath())
	require.NoError(t, err)
	defer b.db.Close()
	b.insert(t.Context(), t, 50000, 500)
	require.NoError(t, b.ch.Exec(t.Context(), "DELETE FROM events WHERE id < 100"))
	_, err = b.db.ExecContext(t.Context(), "INSERT INTO projects VALUES (2, 'two')")
	require.NoError(t, err)
	second, err := b.manager().backup(t.Context())
	require.NoError(t, err)
	assert.Equal(t, Differential, second.Kind)
	assert.Equal(t, first.ID, second.BaseID)
	want = b.content(t)
	b.session.Release(t.Context())

	c := newNodeForRestore(t, cfg)
	require.NoError(t, c.restore(t))
	assert.Equal(t, want, c.content(t))
	db, err := openSQLite(t.Context(), c.dir.SQLitePath())
	require.NoError(t, err)
	defer db.Close()
	var projects int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM projects").Scan(&projects))
	assert.Equal(t, 2, projects)

	// ClickHouse skips parts that carry a higher number than a deletion does, and
	// the restored ones come from a server that had deleted before.
	for _, table := range []string{"events", "events_by_user"} {
		require.NoError(t, c.ch.Exec(t.Context(), "DELETE FROM "+table+" WHERE v = 1"))
		var left uint64
		require.NoError(t, c.ch.QueryRow(t.Context(), "SELECT count() FROM "+table).Scan(&left))
		assert.Zero(t, left, table)
	}
}

// Whoever can write to the bucket decides what the restored tables hold, and
// nothing else: no table, view or address of theirs reaches ClickHouse.
func TestRestoreTakesOnlyDataFromTheBucket(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 1000)
	full, err := a.manager().backup(t.Context())
	require.NoError(t, err)
	want := a.content(t)
	m, err := a.manager().backup(t.Context())
	require.NoError(t, err)
	a.session.Release(t.Context())
	bucket := a.session.bucket
	var called atomic.Bool
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer outside.Close()

	events := backupsKey + m.ID + "/" + eventsDir + "/"
	list := string(bucket.mustGet(t, events+".backup"))
	baseList := string(bucket.mustGet(t, backupsKey+full.ID+"/"+eventsDir+"/.backup"))
	view := string(bucket.mustGet(t, backupsKey+full.ID+"/"+eventsDir+"/metadata/wirelog/mv1.sql"))
	file := func(name, size string) string {
		return strings.Replace(list, "<contents>", "<contents><file><name>"+name+"</name><size>"+size+"</size><checksum>0123456789abcdef0123456789abcdef</checksum></file>", 1)
	}
	for name, test := range map[string]struct {
		want   error
		change map[string]string
	}{
		"a view with other contents": {change: map[string]string{
			events + "metadata/wirelog/mv1.sql": strings.Replace(view, "FROM wirelog.events", "FROM wirelog.events WHERE id = 0", 1),
		}},
		"another table": {change: map[string]string{
			events + "metadata/wirelog/evil.sql": "CREATE TABLE wirelog.evil (a String) ENGINE = URL('" + outside.URL + "', 'CSV')",
			events + ".backup":                   file("metadata/wirelog/evil.sql", "90"),
		}},
		"a path that leads outside": {want: errFileList, change: map[string]string{
			events + ".backup": file("data/wirelog/events/all_1_1_0/../../../../../../evil", "5"),
		}},
		"more data than the disk holds": {want: errNoRoom, change: map[string]string{
			events + ".backup": file("data/wirelog/events/all_9_9_0/data.bin", "9000000000000000"),
		}},
		"a base elsewhere": {want: errFileList, change: map[string]string{
			events + ".backup": regexp.MustCompile(`<base_backup>.*</base_backup>`).ReplaceAllString(list, "<base_backup>S3('"+outside.URL+"/b/x', 'k', 's')</base_backup>"),
		}},
		"a full backup with a base": {want: errFileList, change: map[string]string{
			backupsKey + full.ID + "/" + eventsDir + "/.backup": strings.Replace(baseList, "<contents>", "<base_backup>S3('"+outside.URL+"/b/x', 'k', 's')</base_backup><contents>", 1),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			before := make(map[string][]byte)
			for key, body := range test.change {
				if !strings.HasSuffix(key, "evil.sql") && !strings.HasSuffix(key, "mv1.sql") {
					before[key] = bucket.mustGet(t, key)
				}
				require.NotEqual(t, string(before[key]), body, "the test changed nothing")
				bucket.overwrite(t, key, []byte(body))
			}
			b := newNodeForRestore(t, cfg)
			restoreErr := b.restore(t)
			b.session.Release(t.Context())
			for key, body := range before {
				bucket.overwrite(t, key, body)
			}
			assert.False(t, called.Load(), "ClickHouse called an address from the bucket")
			var extra uint64
			require.NoError(t, b.ch.QueryRow(t.Context(), "SELECT count() FROM system.tables WHERE database = 'wirelog' AND (name = 'evil' OR create_table_query LIKE '%id = 0%')").Scan(&extra))
			assert.Zero(t, extra)
			if test.want != nil {
				require.ErrorIs(t, restoreErr, test.want)
				return
			}
			require.NoError(t, restoreErr)
			assert.Equal(t, want, b.content(t))
		})
	}
}

// newNodeForRestore writes the marker first, because BeginRestore clears the
// directory that ClickHouse is about to use.
func newNodeForRestore(t *testing.T, cfg *BucketConfig) *node {
	t.Helper()
	n := &node{dir: openDir(t), gate: gate.New()}
	require.NoError(t, n.dir.BeginRestore("20200101T000000Z"))
	n.session = NewSession(newTestBucket(t, cfg), n.dir, Timing{})
	server, err := chserver.Start(t.Context(), &chserver.Config{
		DataDir: n.dir.ClickHousePath(), MemoryMB: 1024,
		Bucket: &chserver.Bucket{URL: cfg.URL, Region: cfg.Region, KeyID: cfg.KeyID, KeySecret: cfg.KeySecret},
	})
	require.NoError(t, err)
	t.Cleanup(server.Kill)
	n.server = server
	opts, err := clickhouse.ParseDSN(server.MainDSN())
	require.NoError(t, err)
	n.ch, err = clickhouse.Open(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.ch.Close() })
	return n
}

func TestBackupUnderLoadCutsAllTablesAtOneMoment(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	testCtx := t.Context()
	ctx, stop := context.WithCancel(testCtx)
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				a.insert(testCtx, t, w*10_000_000+i*200, 200)
			}
		})
	}
	wg.Go(func() {
		for ctx.Err() == nil {
			_ = a.ch.Exec(ctx, "OPTIMIZE TABLE events FINAL")
		}
	})
	m := a.manager()
	var last *Manifest
	for range 4 {
		time.Sleep(300 * time.Millisecond)
		var err error
		last, err = m.backup(t.Context())
		require.NoError(t, err)
		assert.Equal(t, last.Tables["events"], last.Tables["events_by_user"], "no two inserts share an ID, so the copies match")
	}
	stop()
	wg.Wait()
	require.NotZero(t, last.Tables["events"])
	a.session.Release(t.Context())

	b := newNodeForRestore(t, cfg)
	require.NoError(t, b.restore(t))
	var events, sessions uint64
	require.NoError(t, b.ch.QueryRow(t.Context(), "SELECT (SELECT count() FROM events), (SELECT sum(n) FROM sessions_agg)").Scan(&events, &sessions))
	assert.Equal(t, last.Tables["events"], events)
	assert.Equal(t, events, sessions)
}

func (b *Bucket) mustGet(t *testing.T, key string) []byte {
	t.Helper()
	obj, err := b.get(t.Context(), key)
	require.NoError(t, err)
	return obj.body
}

func (b *Bucket) overwrite(t *testing.T, key string, body []byte) {
	t.Helper()
	require.NoError(t, b.putStream(t.Context(), key, bytes.NewReader(body)))
}

func TestRestoreRefusesDamagedBackups(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 5000)
	older, err := a.manager().backup(t.Context())
	require.NoError(t, err)
	a.insert(t.Context(), t, 5000, 5000)
	m, err := a.manager().backup(t.Context())
	require.NoError(t, err)
	a.session.Release(t.Context())
	bucket := a.session.bucket
	dir := backupsKey + m.ID + "/"
	manifest := bucket.mustGet(t, dir+manifestName)
	edit := func(change func(*Manifest)) func() {
		return func() {
			var next Manifest
			require.NoError(t, json.Unmarshal(manifest, &next))
			change(&next)
			raw, encodeErr := json.Marshal(&next)
			require.NoError(t, encodeErr)
			bucket.overwrite(t, dir+manifestName, raw)
		}
	}
	snapshot := bucket.mustGet(t, dir+sqliteObject)
	baseManifest := bucket.mustGet(t, backupsKey+older.ID+"/"+manifestName)
	missing := findObject(t, bucket, dir+eventsDir+"/data/", "/data.bin")
	missingBody := bucket.mustGet(t, missing)

	for _, tt := range []struct {
		want   error
		damage func()
		name   string
	}{
		{errSQLiteHash, func() {
			// A valid database, but not the one the manifest describes.
			bucket.overwrite(t, dir+sqliteObject, bucket.mustGet(t, backupsKey+older.ID+"/"+sqliteObject))
			edit(func(m *Manifest) { m.SQLite.SHA256 = strings.Repeat("0", 64) })()
		}, "different SQLite file"},
		{nil, func() { bucket.overwrite(t, dir+sqliteObject, snapshot[:len(snapshot)/2]) }, "truncated SQLite file"},
		{errSQLiteHash, func() { bucket.overwrite(t, dir+sqliteObject, []byte("not gzip")) }, "garbage SQLite file"},
		{nil, edit(func(m *Manifest) { m.SQLite.CompressedBytes = 20 }), "more data than announced"},
		{errManifest, edit(func(m *Manifest) { m.WireLogVersion = strings.Repeat("x", maxManifest) }), "oversized manifest"},
		{errRowCounts, edit(func(m *Manifest) { m.Tables["events"]++ }), "row counts differ"},
		{errRowCounts, edit(func(m *Manifest) { delete(m.Tables, "sessions_agg") }), "unexpected table"},
		{errNewerFormat, edit(func(m *Manifest) { m.Format = 2 }), "newer format"},
		{errNewerDatabase, edit(func(m *Manifest) { m.ClickHouseVersion = "99.1.1.1" }), "newer ClickHouse"},
		{errManifest, func() { bucket.overwrite(t, dir+manifestName, []byte("{")) }, "unreadable manifest"},
		{errBaseMissing, func() { require.NoError(t, bucket.delete(t.Context(), backupsKey+older.ID+"/"+manifestName)) }, "base missing"},
		{errEventsRestore, func() { require.NoError(t, bucket.delete(t.Context(), missing)) }, "events file missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.damage()
			b := newNodeForRestore(t, cfg)
			err := b.restore(t)
			require.Error(t, err)
			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
			}
			assert.NotContains(t, err.Error(), "SENTINEL")
			assert.Equal(t, instance.DiskRestoring, b.dir.View().Kind, "never usable after a failed restore")
			var owner ownerDoc
			require.NoError(t, json.Unmarshal(bucket.mustGet(t, instanceKey), &owner))
			assert.Equal(t, a.dir.DiskID(), owner.ActiveDisk, "a failed restore must not make the good disk stale")
			b.session.Release(t.Context())

			bucket.overwrite(t, dir+manifestName, manifest)
			bucket.overwrite(t, dir+sqliteObject, snapshot)
			bucket.overwrite(t, missing, missingBody)
			bucket.overwrite(t, backupsKey+older.ID+"/"+manifestName, baseManifest)
		})
	}

	t.Run("repaired", func(t *testing.T) {
		require.NoError(t, newNodeForRestore(t, cfg).restore(t))
	})
}

// Whoever can write to the bucket can also write a matching hash.
func TestRestoreRefusesASnapshotThatRunsSomething(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	m, err := a.manager().backup(t.Context())
	require.NoError(t, err)
	a.session.Release(t.Context())
	bucket, dir := a.session.bucket, backupsKey+m.ID+"/"
	b := newNodeForRestore(t, cfg)
	for name, planted := range map[string]string{
		"trigger":       "CREATE TRIGGER t AFTER INSERT ON projects BEGIN DELETE FROM projects; END",
		"view":          "CREATE VIEW v AS SELECT * FROM projects",
		"virtual table": "CREATE VIRTUAL TABLE f USING fts5(x)",
	} {
		path := filepath.Join(t.TempDir(), "x.db")
		db, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), "CREATE TABLE projects (id INTEGER PRIMARY KEY, note TEXT); "+planted)
		require.NoError(t, errors.Join(err, db.Close()))
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		var zipped bytes.Buffer
		zip := gzip.NewWriter(&zipped)
		_, err = zip.Write(raw)
		require.NoError(t, errors.Join(err, zip.Close()))
		next, sum := *m, sha256.Sum256(raw)
		next.SQLite = SQLiteFile{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(raw)), CompressedBytes: int64(zipped.Len())}
		body, err := json.Marshal(&next)
		require.NoError(t, err)
		bucket.overwrite(t, dir+manifestName, body)
		bucket.overwrite(t, dir+sqliteObject, zipped.Bytes())
		b.session.forget([]string{m.ID})
		require.ErrorIs(t, b.restore(t), errSQLiteForeign, name)
		assert.NoFileExists(t, b.dir.SQLitePath())
	}
}

func TestDamagedDatabaseIsNotBackedUp(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	conn, err := a.db.Conn(t.Context())
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE strict_one (n INTEGER CHECK (n > 0));
		PRAGMA ignore_check_constraints = ON; INSERT INTO strict_one VALUES (-1)`)
	require.NoError(t, errors.Join(err, conn.Close()))
	require.ErrorIs(t, a.manager().backupOnce(t.Context()), errSQLiteDamaged)
	found, err := a.session.look(t.Context())
	require.NoError(t, err)
	assert.Empty(t, found.complete)
}

func findObject(t *testing.T, b *Bucket, prefix, suffix string) string {
	t.Helper()
	for info := range b.client.ListObjects(t.Context(), b.name, minio.ListObjectsOptions{Prefix: b.prefix + prefix, Recursive: true}) {
		require.NoError(t, info.Err)
		if strings.HasSuffix(info.Key, suffix) {
			return strings.TrimPrefix(info.Key, b.prefix)
		}
	}
	t.Fatalf("no object %s*%s", prefix, suffix)
	return ""
}

func TestLeaseAllowsOneHolder(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	bucket := newTestBucket(t, cfg)
	const ttl = 2 * time.Second
	ctx := t.Context()
	a, b := newLease(bucket, openDir(t), ttl), newLease(bucket, openDir(t), ttl)

	// Together: exactly one wins, every time.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for _, l := range []*lease{a, b} {
		wg.Go(func() {
			if l.acquire(ctx) == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, wins.Load())
	if !a.held {
		a, b = b, a
	}

	err := b.acquire(ctx)
	require.ErrorIs(t, err, ErrLeaseHeld)
	require.NoError(t, a.renew(ctx))
	require.NoError(t, a.acquire(ctx), "the same disk takes its own lease at once")
	assert.EqualValues(t, 2, a.epoch)

	require.NoError(t, a.release(ctx))
	require.ErrorIs(t, a.renew(ctx), errNoLease)
	require.NoError(t, b.acquire(ctx), "released: free at once")

	time.Sleep(ttl + 1500*time.Millisecond)
	assert.False(t, b.fresh())
	require.NoError(t, a.acquire(ctx), "expired")
	require.ErrorIs(t, b.renew(ctx), ErrLeaseLost)
	require.ErrorIs(t, b.renew(ctx), ErrLeaseLost, "whoever asks next hears it too")
	require.NoError(t, a.renew(ctx), "the loser changed nothing")
}

func TestLeaseSurvivesLostAnswersAndDeletion(t *testing.T) {
	t.Parallel()
	bucket := newTestBucket(t, bucketConfig(t))
	ctx := t.Context()
	a := newLease(bucket, openDir(t), time.Minute)
	require.NoError(t, a.acquire(ctx))

	known := a.etag
	require.NoError(t, a.renew(ctx))
	a.etag = known // as if the answer to that renewal never arrived
	require.NoError(t, a.renew(ctx))

	require.NoError(t, bucket.delete(ctx, leaseKey))
	require.NoError(t, a.renew(ctx), "deleted by hand while running")
	assert.EqualValues(t, 1, a.epoch)
}

func TestLeaseTellsACopiedDiskApart(t *testing.T) {
	t.Parallel()
	bucket := newTestBucket(t, bucketConfig(t))
	ctx := t.Context()
	root, copied := t.TempDir(), t.TempDir()
	original, err := instance.Open(root)
	require.NoError(t, err)
	defer original.Close()
	require.NoError(t, original.Create("I"))
	require.NoError(t, os.CopyFS(copied+"/x", os.DirFS(root)))
	clone, err := instance.Open(copied + "/x")
	require.NoError(t, err)
	defer clone.Close()
	require.Equal(t, original.DiskID(), clone.DiskID())

	a, b := newLease(bucket, original, time.Minute), newLease(bucket, clone, time.Minute)
	require.NoError(t, a.acquire(ctx))
	err = b.acquire(ctx)
	require.ErrorIs(t, err, ErrLeaseHeld)
	assert.Contains(t, err.Error(), "copy of this data directory")
	require.NoError(t, a.renew(ctx))
}

// A copy made while the original runs has the ID and the epoch of the lease.
func TestACopyOfARunningDiskLooksForASignOfLife(t *testing.T) {
	t.Parallel()
	bucket := newTestBucket(t, bucketConfig(t))
	ctx := t.Context()
	root, copied := t.TempDir(), t.TempDir()+"/x"
	original, err := instance.Open(root)
	require.NoError(t, err)
	require.NoError(t, original.Create("I"))
	const ttl = 6 * time.Second
	a := newLease(bucket, original, ttl)
	require.NoError(t, a.acquire(ctx))
	require.NoError(t, os.CopyFS(copied, os.DirFS(root)))
	clone, err := instance.Open(copied)
	require.NoError(t, err)
	defer clone.Close()

	running, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for running.Err() == nil {
			assert.NoError(t, a.renew(ctx))
			sleep(running, time.Second)
		}
	}()
	b := newLease(bucket, clone, ttl)
	err = b.acquire(ctx)
	require.ErrorIs(t, err, ErrLeaseHeld)
	assert.Contains(t, err.Error(), "copy of this data directory")
	stop()
	<-stopped
	require.NoError(t, original.Close())

	// A crash and a restart in the same place need no wait, a move takes one.
	again, err := instance.Open(root)
	require.NoError(t, err)
	defer again.Close()
	began := time.Now()
	require.NoError(t, newLease(bucket, again, ttl).acquire(ctx))
	assert.Less(t, time.Since(began), 2*time.Second)
	moved := t.TempDir() + "/x"
	require.NoError(t, os.CopyFS(moved, os.DirFS(root)))
	elsewhere, err := instance.Open(moved)
	require.NoError(t, err)
	defer elsewhere.Close()
	require.NoError(t, newLease(bucket, elsewhere, ttl).acquire(ctx), "nobody renews it")
}

// A container that is paused in the middle of a request, loses its claim and then
// wakes up must not change what its successor sees.
func TestStopWhileEnteringReleasesTheBucket(t *testing.T) {
	t.Parallel()
	for name, method := range map[string]string{"while taking the claim": http.MethodPut, "during the look after it": http.MethodGet} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			direct := bucketConfig(t)
			proxy, cfg := newProxy(t, direct)
			a := NewSession(newTestBucket(t, cfg), openDir(t), Timing{})
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			var taking atomic.Bool
			proxy.Set(func(r *http.Request) int {
				if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+leaseKey) {
					taking.Store(true)
				}
				if taking.Load() && r.Method == method {
					stop()
				}
				return backuptest.Pass
			})
			_, _ = a.Enter(ctx)
			require.True(t, taking.Load())
			require.Error(t, ctx.Err())
			a.Release(ctx) // as the supervisor does
			doc, _, _, err := a.lease.read(t.Context())
			require.NoError(t, err)
			assert.True(t, doc.Released, "a successor would wait for the claim to end")
		})
	}
}

func TestPausedWriterChangesNothingForItsSuccessor(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		method, suffix string
		retention      bool
	}{
		"before the manifest":       {method: http.MethodPut, suffix: "/" + manifestName},
		"before the record":         {method: http.MethodPut, suffix: "/" + instanceKey},
		"before removing":           {method: http.MethodPut, suffix: "/" + instanceKey, retention: true},
		"in the middle of removing": {method: http.MethodDelete, suffix: "/" + manifestName, retention: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			direct := bucketConfig(t)
			proxy, cfg := newProxy(t, direct)
			a := fresh(t, cfg, Timing{LeaseTTL: 2 * time.Second})
			a.insert(t.Context(), t, 0, 100)
			clock := time.Now()
			m := a.manager(func(o *Options) { o.Now = func() time.Time { return clock }; o.Retain = day })
			backUp := func() error { _, err := m.backup(t.Context()); return err }
			require.NoError(t, backUp())
			act := backUp
			if test.retention {
				clock = clock.Add(8 * day)
				require.NoError(t, a.session.lease.renew(t.Context()))
				require.NoError(t, backUp())
				act = func() error { return m.applyRetention(t.Context()) }
			}
			b := NewSession(newTestBucket(t, direct), openDir(t), Timing{})
			var seen *contents
			var once sync.Once
			proxy.Set(func(r *http.Request) int {
				if r.Method == test.method && strings.HasSuffix(r.URL.Path, test.suffix) {
					once.Do(func() {
						time.Sleep(3500 * time.Millisecond)
						decision, err := b.Enter(t.Context())
						if assert.NoError(t, err) && assert.Equal(t, instance.Restore, decision.Action, decision.Reason) {
							seen, _ = b.look(t.Context())
						}
					})
				}
				return backuptest.Pass
			})
			err := act()
			if test.method == http.MethodPut {
				require.Error(t, err)
			} // else the removal was on record before the pause
			require.NotNil(t, seen)
			require.NotEmpty(t, seen.complete)
			now, err := NewSession(newTestBucket(t, direct), openDir(t), Timing{}).look(t.Context())
			require.NoError(t, err)
			assert.Equal(t, seen.complete, now.complete)
			assert.Equal(t, seen.owner, now.owner)
			for _, id := range seen.complete {
				findObject(t, b.bucket, backupsKey+id+"/"+eventsDir+"/", ".backup")
			}
			require.NoError(t, b.Claim(t.Context(), "I"), "the successor goes live undisturbed")
		})
	}
}

func TestErasedRowsLeaveTheFilesBeforeAFullBackup(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	ctx := t.Context()
	a.insert(ctx, t, 0, 1000)
	marker := rand.Text() + rand.Text()
	add := func(id int) {
		require.NoError(t, a.ch.Exec(ctx, "INSERT INTO events VALUES ("+strconv.Itoa(id)+", 1, '"+marker+"')"))
	}
	erase := func() {
		for _, table := range []string{"events", "events_by_user"} {
			require.NoError(t, a.ch.Exec(ctx, "DELETE FROM "+table+" WHERE s = '"+marker+"'"))
		}
		// Its states carry the text as well.
		require.NoError(t, a.ch.Exec(ctx, "DELETE FROM sessions_agg WHERE k < 5"))
	}
	holds := func(id string) bool {
		prefix := a.session.bucket.prefix + backupsKey + id + "/"
		for info := range a.session.bucket.client.ListObjects(ctx, a.session.bucket.name, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
			require.NoError(t, info.Err)
			body, err := a.session.bucket.open(ctx, strings.TrimPrefix(info.Key, a.session.bucket.prefix))
			require.NoError(t, err)
			raw, err := io.ReadAll(body)
			require.NoError(t, errors.Join(err, body.Close()))
			if bytes.Contains(raw, []byte(marker)) {
				return true
			}
		}
		return false
	}
	clock := time.Now()
	m := a.manager(func(o *Options) { o.Now = func() time.Time { return clock } })
	backUp := func() *Manifest {
		made, err := m.backup(ctx)
		require.NoError(t, err)
		return made
	}
	add(5000)
	require.True(t, holds(backUp().ID), "the search works")
	erase()
	add(5001)
	erase()
	clock = clock.Add(8 * day)
	full := backUp()
	require.Equal(t, Full, full.Kind)
	assert.False(t, holds(full.ID))
	assert.EqualValues(t, 1000, full.Tables["events"], "rows in the files, deleted or not")
	assert.EqualValues(t, 1000, full.Tables["events_by_user"])

	// Without a bucket nothing else would ever ask for it.
	add(5002)
	erase()
	alone := NewManager(&Options{Session: NewSession(nil, a.dir, Timing{}), Dir: a.dir, Gate: a.gate})
	running, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- alone.Run(running, a.source()) }()
	requireNothingMasked(t, a)
	stop()
	require.NoError(t, <-done)
}

func requireNothingMasked(t *testing.T, n *node) {
	t.Helper()
	require.Eventually(t, func() bool {
		var left uint64
		err := n.ch.QueryRow(t.Context(), "SELECT count() FROM system.parts WHERE active AND has_lightweight_delete").Scan(&left)
		return err == nil && left == 0
	}, 20*time.Second, 50*time.Millisecond)
}

func TestErasedRowsLeaveTheFilesWithoutTheBucket(t *testing.T) {
	t.Parallel()
	for name, connected := range map[string]bool{"away since the start": false, "every backup fails": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			proxy, cfg := newProxy(t, bucketConfig(t))
			a := fresh(t, cfg, Timing{Reconnect: 100 * time.Millisecond})
			a.insert(t.Context(), t, 0, 100)
			_, err := a.manager().backup(t.Context()) // so that the next full one, which purges, is a week away
			require.NoError(t, err)
			if !connected {
				a.session.Release(t.Context())
			}
			require.NoError(t, a.ch.Exec(t.Context(), "DELETE FROM events WHERE id < 5"))
			proxy.Cut(true)
			m := a.manager(func(o *Options) { o.Connected = connected; o.Interval = 100 * time.Millisecond })
			running, stop := context.WithCancel(t.Context())
			defer stop()
			done := make(chan error, 1)
			go func() { done <- m.Run(running, a.source()) }()
			requireNothingMasked(t, a)
			stop()
			require.NoError(t, <-done)
		})
	}
}

func TestStopDoesNotInterruptTheFlushOfABackup(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	ctx, stop := context.WithCancel(t.Context())
	m := a.manager()
	var interrupted error
	m.source.Flush = func(flushing context.Context) error {
		stop()
		interrupted = flushing.Err()
		_, limited := flushing.Deadline()
		assert.True(t, limited)
		return nil
	}
	_, err := m.backup(ctx)
	require.Error(t, err)
	require.Error(t, ctx.Err())
	assert.NoError(t, interrupted)
}

// While a virtual machine is suspended, Linux stops the clock that says how old
// our claim is. Meanwhile a successor can have listed the backup.
func TestDiscardAsksWhetherTheClaimStillHolds(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	backup, err := a.manager().backup(t.Context())
	require.NoError(t, err)
	b := newLease(newTestBucket(t, cfg), openDir(t), time.Minute)
	_, etag, _, err := b.read(t.Context())
	require.NoError(t, err)
	require.NoError(t, b.write(t.Context(), 99, etag, false))
	require.True(t, a.session.lease.fresh(), "by our own clock")
	a.manager().discard(t.Context(), backup.ID)
	assert.NotEmpty(t, a.session.bucket.mustGet(t, backupsKey+backup.ID+"/"+manifestName))
}

// Such a record came from a version that kept no list. Taking that for an empty
// one would start over, and delete every backup a day later.
func TestRecordWithoutAListIsNotAnEmptyBucket(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	bucket := a.session.bucket
	assert.Contains(t, string(bucket.mustGet(t, instanceKey)), `"backups":[]`, "an empty list is a list")
	a.insert(t.Context(), t, 0, 100)
	m := a.manager()
	made, err := m.backup(t.Context())
	require.NoError(t, err)
	var record map[string]any
	require.NoError(t, json.Unmarshal(bucket.mustGet(t, instanceKey), &record))
	delete(record, "backups")
	old, err := json.Marshal(record)
	require.NoError(t, err)
	bucket.overwrite(t, instanceKey, old)

	m.opts.Now = func() time.Time { return time.Now().Add(100 * day) }
	require.ErrorIs(t, m.applyRetention(t.Context()), errNoList)
	_, err = m.backup(t.Context())
	require.ErrorIs(t, err, errNoList)
	a.session.Release(t.Context())
	b := NewSession(newTestBucket(t, cfg), openDir(t), Timing{})
	for name, s := range map[string]*Session{"the same disk": a.session, "an empty disk": b} {
		decision, enterErr := s.Enter(t.Context())
		require.NoError(t, enterErr, name)
		assert.Equal(t, instance.Refuse, decision.Action, name)
		assert.Contains(t, decision.Reason, "does not list its backups", name)
		assert.Contains(t, decision.Reason, made.ID, name)
	}
	assert.Equal(t, old, bucket.mustGet(t, instanceKey))
	assert.NotEmpty(t, bucket.mustGet(t, backupsKey+made.ID+"/"+manifestName))

	// What the guide says to do.
	require.NoError(t, bucket.delete(t.Context(), instanceKey))
	require.NoError(t, newNodeForRestore(t, cfg).restore(t))
}

func TestLongListOfBackups(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := NewSession(newTestBucket(t, cfg), openDir(t), Timing{})
	enter := func(s *Session) instance.Decision {
		decision, err := s.Enter(t.Context())
		require.NoError(t, err)
		return decision
	}
	require.Equal(t, instance.Fresh, enter(a).Action)
	require.NoError(t, a.Claim(t.Context(), "I"))
	require.NoError(t, a.dir.Create("I"))
	// What the settings allow, and the week by which a set outlives them.
	list := slices.Repeat([]string{"20200101T000000Z"}, MaxKept+7*24*12+1000)
	require.NoError(t, a.commit(t.Context(), list))
	require.NoError(t, a.commit(t.Context(), list), "what was written can be read")
	require.ErrorIs(t, a.commit(t.Context(), slices.Repeat(list, 5)), errTooLarge, "and nothing else is written")
	a.Release(t.Context())
	assert.Equal(t, instance.Start, enter(a).Action)
	a.Release(t.Context())

	a.bucket.overwrite(t, instanceKey, bytes.Repeat([]byte(" "), maxOwner+1))
	assert.Equal(t, instance.StartUnprotected, enter(a).Action, "the disk is fine")
	assert.Equal(t, instance.Refuse, enter(NewSession(newTestBucket(t, cfg), openDir(t), Timing{})).Action)
}

// ClickHouse compares the host in lower case with the one that we allow.
func TestHostInCapitals(t *testing.T) {
	t.Parallel()
	cfg := *bucketConfig(t)
	var err error
	cfg.URL, err = CheckBucketURL(strings.Replace(cfg.URL, "127.0.0.1", "LOCALHOST", 1))
	require.NoError(t, err)
	require.Contains(t, strings.ToLower(cfg.URL), "localhost")
	a := fresh(t, &cfg, Timing{})
	a.insert(t.Context(), t, 0, 100)
	_, err = a.manager().backup(t.Context())
	require.NoError(t, err)
	a.session.Release(t.Context())
	require.NoError(t, newNodeForRestore(t, &cfg).restore(t))
}

func TestTwoAttemptsNeverShareADirectory(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	m := a.manager()
	found, err := a.session.look(t.Context())
	require.NoError(t, err)
	now := time.Now()
	m.opts.Now = func() time.Time { return now }
	first, err := m.claimID(t.Context(), found)
	require.NoError(t, err)
	second, err := m.claimID(t.Context(), found) // of somebody who looked at the same time
	require.NoError(t, err)
	assert.Greater(t, second, first)
}

func TestErasureAfterABackupFromTheFuture(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 100)
	m := a.manager()
	m.opts.Now = func() time.Time { return time.Now().Add(3650 * day) }
	_, err := m.backup(t.Context())
	require.NoError(t, err)
	m.opts.Now = a.session.bucket.Now // somebody corrected the clock
	require.NoError(t, m.RecordErasure(t.Context(), "one", []byte("1")))
	require.NoError(t, m.applyRetention(t.Context()))
	a.session.Release(t.Context())
	b := newNodeForRestore(t, cfg)
	require.NoError(t, b.restore(t))
	assert.Equal(t, map[string][]byte{"erasures/one": []byte("1")}, b.recorded)
}

func TestStoreWithoutAClockIsNotUsed(t *testing.T) {
	t.Parallel()
	cfg := &BucketConfig{
		URL: (&backuptest.Stub{NoDate: true}).Start(t), KeyID: backuptest.Key, KeySecret: backuptest.Secret, Region: backuptest.Region,
	}
	for want, dir := range map[instance.Action]*instance.Dir{instance.Refuse: openDir(t), instance.StartUnprotected: openDir(t)} {
		if want == instance.StartUnprotected {
			require.NoError(t, dir.Create("I"))
		}
		decision, err := NewSession(newTestBucket(t, cfg), dir, Timing{}).Enter(t.Context())
		require.NoError(t, err)
		assert.Equal(t, want, decision.Action)
		assert.Contains(t, decision.Reason, "no Date header")
	}
}

func TestOneLostAnswerDoesNotCondemnTheStore(t *testing.T) {
	t.Parallel()
	proxy, cfg := newProxy(t, bucketConfig(t))
	var once atomic.Bool
	proxy.Set(func(r *http.Request) int {
		if r.Method == http.MethodPut && once.CompareAndSwap(false, true) {
			return backuptest.LoseAnswer
		}
		return backuptest.Pass
	})
	require.NoError(t, newTestBucket(t, cfg).checkConditionalWrites(t.Context(), "probe"))
}

func TestStoreWithoutConditionalWritesIsRefused(t *testing.T) {
	t.Parallel()
	for name, store := range map[string]*backuptest.Stub{
		"ignores If-None-Match": {IgnoreNoneMatch: true},
		"ignores If-Match":      {IgnoreMatch: true},
		"answers 501":           {NotImplemented: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSession(newTestBucket(t, &BucketConfig{
				URL: store.Start(t), KeyID: backuptest.Key, KeySecret: backuptest.Secret, Region: backuptest.Region,
			}), openDir(t), Timing{})
			decision, err := s.Enter(t.Context())
			require.NoError(t, err)
			assert.Equal(t, instance.Refuse, decision.Action)
			assert.Contains(t, decision.Reason, "conditional writes")
		})
	}
	// The stub itself is not the reason, and neither is MinIO.
	for _, base := range []string{(&backuptest.Stub{}).Start(t), bucketConfig(t).URL} {
		cfg := &BucketConfig{URL: base, KeyID: backuptest.Key, KeySecret: backuptest.Secret, Region: backuptest.Region}
		require.NoError(t, newTestBucket(t, cfg).checkConditionalWrites(t.Context(), "probe"))
	}
}

func TestUnusableBucketDecisions(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	wrongKey, wrongID, wrongBucket, dead := *cfg, *cfg, *cfg, *cfg
	wrongKey.KeySecret = "WRONGSENTINEL"
	wrongID.KeyID = "WRONGSENTINEL"
	wrongBucket.URL = strings.Replace(cfg.URL, "/bucket/", "/nothere/", 1)
	dead.URL = "http://127.0.0.1:1/bucket/"
	for name, broken := range map[string]*BucketConfig{"secret": &wrongKey, "key ID": &wrongID, "bucket": &wrongBucket, "dead": &dead} {
		t.Run(name, func(t *testing.T) {
			empty := NewSession(newTestBucket(t, broken), openDir(t), Timing{})
			decision, err := empty.Enter(t.Context())
			require.NoError(t, err)
			assert.Equal(t, instance.Refuse, decision.Action, "never start empty by accident")
			assert.NotContains(t, decision.Reason, "SENTINEL")

			dir := openDir(t)
			require.NoError(t, dir.Create("I"))
			decision, err = NewSession(newTestBucket(t, broken), dir, Timing{}).Enter(t.Context())
			require.NoError(t, err)
			assert.Equal(t, instance.StartUnprotected, decision.Action)
			assert.NotContains(t, decision.Reason, "SENTINEL")
		})
	}
}

func TestRetentionInARealBucket(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 10000)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := a.manager(func(o *Options) { o.Now = func() time.Time { return clock }; o.Retain = 10 * day })
	ctx := t.Context()
	run := func(after time.Duration) string {
		clock = clock.Add(after)
		a.insert(ctx, t, int(clock.Unix()%1_000_000)*10, 50)
		made, err := m.backup(ctx)
		require.NoError(t, err)
		require.NoError(t, m.applyRetention(ctx))
		return made.ID
	}
	f1, d1 := run(0), run(2*day)
	f2, d2 := run(6*day), run(3*day) // day 8, 11
	require.NoError(t, a.session.bucket.overwriteErr(ctx, backupsKey+"20260103T120000Z/events/left", []byte("x")))
	found, err := a.session.look(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{f1, d1, f2, d2}, found.complete)
	assert.Equal(t, f1, found.manifest(d1).BaseID)
	assert.Equal(t, f2, found.manifest(d2).BaseID)

	d3 := run(2 * day) // day 13: the first week's last backup is 11 days old
	found, err = a.session.look(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{f2, d2, d3}, found.complete)
	assert.Empty(t, found.unfinished)
	assert.ElementsMatch(t, []string{f2, d2, d3}, a.dir.View().Known)
	leftovers, err := a.session.bucket.listDirs(ctx, backupsKey)
	require.NoError(t, err)
	assert.Equal(t, []string{f2, d2, d3}, leftovers, "the files are gone too")

	clock = clock.Add(3650 * day)
	require.NoError(t, m.applyRetention(ctx))
	want := a.content(t)
	a.session.Release(ctx)
	b := newNodeForRestore(t, cfg)
	require.NoError(t, b.restore(t), "the newest set survives any age and still restores")
	assert.Equal(t, want, b.content(t))
}

// overwriteErr is overwrite for places that check the error themselves.
func (b *Bucket) overwriteErr(ctx context.Context, key string, body []byte) error {
	return b.putStream(ctx, key, bytes.NewReader(body))
}

func newProxy(t *testing.T, cfg *BucketConfig) (*backuptest.Proxy, *BucketConfig) {
	t.Helper()
	out := *cfg
	var proxy *backuptest.Proxy
	proxy, out.URL = backuptest.NewProxy(t, cfg.URL)
	return proxy, &out
}

func TestManifestWithALostAnswerStillCounts(t *testing.T) {
	t.Parallel()
	proxy, cfg := newProxy(t, bucketConfig(t))
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 100)
	proxy.Set(func(r *http.Request) int {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, manifestName) {
			return backuptest.LoseAnswer
		}
		return backuptest.Pass
	})
	made, err := a.manager().backup(t.Context())
	require.NoError(t, err)
	found, err := a.session.look(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{made.ID}, found.complete)
}

func TestFailedBackupLeavesNothingAndIsForgotten(t *testing.T) {
	t.Parallel()
	proxy, cfg := newProxy(t, bucketConfig(t))
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 100)
	proxy.Set(func(r *http.Request) int {
		if strings.HasSuffix(r.URL.Path, sqliteObject) {
			return backuptest.Refuse
		}
		return backuptest.Pass
	})
	m := a.manager()
	require.Error(t, m.backupOnce(t.Context()))
	assert.Equal(t, StateFailing, m.Status().State)
	left, err := a.session.bucket.listDirs(t.Context(), backupsKey)
	require.NoError(t, err)
	assert.Empty(t, left)
	assert.Empty(t, a.dir.View().Known)

	proxy.Set(func(*http.Request) int { return backuptest.Pass })
	require.NoError(t, m.backupOnce(t.Context()))
	assert.Equal(t, StateOK, m.Status().State)
}

func TestLosingTheLeaseEndsTheManagerWithoutAManifest(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{LeaseTTL: 2 * time.Second, LeaseRenew: 200 * time.Millisecond})
	a.insert(t.Context(), t, 0, 100)
	started := make(chan struct{})
	m := a.manager(func(o *Options) {
		o.Failpoint = func(name string) {
			if name == "backup-after-events" {
				close(started)
				time.Sleep(time.Second)
			}
		}
	})
	done := make(chan error, 1)
	go func() { done <- runWithLease(t.Context(), m, a) }()
	<-started
	// A successor that judged the lease expired.
	doc, etag, _, err := a.session.lease.read(t.Context())
	require.NoError(t, err)
	doc.Holder, doc.Epoch = "someone-else", doc.Epoch+1
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	for {
		_, err = a.session.bucket.replace(t.Context(), leaseKey, etag, raw)
		if !errors.Is(err, errConditionFailed) {
			break
		}
		_, etag, _, err = a.session.lease.read(t.Context())
		require.NoError(t, err)
	}
	require.NoError(t, err)
	select {
	case err = <-done:
		require.ErrorIs(t, err, ErrLeaseLost)
	case <-time.After(10 * time.Second):
		t.Fatal("the manager kept running")
	}
	found, err := a.session.look(t.Context())
	require.NoError(t, err)
	assert.Empty(t, found.complete)
}

func TestManagerRidesOutAnOutage(t *testing.T) {
	t.Parallel()
	proxy, cfg := newProxy(t, bucketConfig(t))
	a := fresh(t, cfg, Timing{LeaseTTL: 2 * time.Second, LeaseRenew: 200 * time.Millisecond, Reconnect: 200 * time.Millisecond})
	a.session.Release(t.Context())
	var down atomic.Bool
	down.Store(true)
	proxy.Set(func(*http.Request) int {
		if down.Load() {
			return backuptest.Refuse
		}
		return backuptest.Pass
	})
	m := a.manager(func(o *Options) { o.Connected = false; o.Interval = 2 * time.Second })
	m.ReportOutage("not reached yet")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runWithLease(ctx, m, a) }()
	state := func(want State) func() bool { return func() bool { return m.Status().State == want } }
	assert.Equal(t, StateFailing, m.Status().State)
	require.ErrorIs(t, m.Start(), ErrNotConnected)
	down.Store(false)
	require.Eventually(t, state(StateOK), 20*time.Second, 50*time.Millisecond, "connects late and backs up")
	down.Store(true)
	require.Eventually(t, state(StateFailing), 20*time.Second, 50*time.Millisecond)
	time.Sleep(3 * time.Second) // longer than the lease lasts
	down.Store(false)
	require.Eventually(t, state(StateOK), 20*time.Second, 50*time.Millisecond, "nobody took over, so it carries on")
	cancel()
	require.NoError(t, <-done)
}

func TestErasuresOutliveTheDisk(t *testing.T) {
	t.Parallel()
	cfg := bucketConfig(t)
	a := fresh(t, cfg, Timing{})
	a.insert(t.Context(), t, 0, 100)
	m := a.manager()
	_, err := m.backup(t.Context())
	require.NoError(t, err)
	require.NoError(t, m.RecordErasure(t.Context(), "one", []byte("1")))
	require.NoError(t, m.RecordErasure(t.Context(), "one", []byte("1")), "it is there already")

	// Kept while a backup that lacks it exists, and removed after that.
	found, err := a.session.look(t.Context())
	require.NoError(t, err)
	kept := func() int {
		names, listErr := a.session.bucket.listErasures(t.Context())
		require.NoError(t, listErr)
		return len(names)
	}
	require.NoError(t, a.session.dropErasures(t.Context(), found.manifests[0]))
	assert.Equal(t, 1, kept())

	a.session.Release(t.Context())
	require.ErrorIs(t, m.RecordErasure(t.Context(), "two", []byte("3")), errNoLease, "only the holder writes")
	b := newNodeForRestore(t, cfg)
	require.NoError(t, b.restore(t))
	assert.Equal(t, map[string][]byte{"erasures/one": []byte("1")}, b.recorded)

	b.session.bucket.clockOffset.Store(int64(2 * erasureMargin))
	later := time.Now().Add(erasureMargin + time.Minute).UTC().Format(idLayout)
	require.NoError(t, b.session.dropErasures(t.Context(), &Manifest{ID: later}))
	assert.Zero(t, kept())
}

// runWithLease runs a manager the way the supervisor does.
func runWithLease(ctx context.Context, m *Manager, n *node) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		err := m.KeepLease(ctx)
		if err != nil {
			cancel(err)
		}
	}()
	err := m.Run(ctx, n.source())
	cause := context.Cause(ctx)
	if cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func TestStartRunsOneBackupNow(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	m := a.manager()
	m.tracker.connected = false // until Run
	require.ErrorIs(t, m.Start(), ErrNotConnected)
	require.ErrorIs(t, m.RecordErasure(t.Context(), "early", []byte("x")), ErrNotConnected, "this disk may be stale")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runWithLease(ctx, m, a) }()
	settled := func() bool { s := m.Status(); return !s.Running && s.LastBackup != "" }
	require.Eventually(t, settled, 20*time.Second, 10*time.Millisecond)
	first := m.Status()
	require.NoError(t, m.Start())
	require.NoError(t, m.Start(), "asking twice is one backup")
	assert.True(t, m.Status().Running)
	require.Eventually(t, settled, 20*time.Second, 10*time.Millisecond)
	assert.Greater(t, m.Status().LastBackup, first.LastBackup)
	found, err := a.session.look(ctx)
	require.NoError(t, err)
	assert.Len(t, found.complete, 2)
	assert.NotContains(t, m.Status().Bucket, backuptest.Key)
	cancel()
	require.NoError(t, <-done)
}

func TestEveryRenewalChangesTheLease(t *testing.T) {
	t.Parallel()
	bucket := newTestBucket(t, bucketConfig(t))
	a := newLease(bucket, openDir(t), time.Minute)
	require.NoError(t, a.acquire(t.Context()))
	seen := a.etag // by a container that finds the lease expired just now
	require.NoError(t, a.renew(t.Context()))
	_, err := bucket.replace(t.Context(), leaseKey, seen, []byte("{}"))
	require.ErrorIs(t, err, errConditionFailed, "a takeover must lose against a renewal it did not see")
}

func TestLostLeaseEndsTheProcessWhoeverFindsOut(t *testing.T) {
	t.Parallel()
	for name, find := range map[string]func(context.Context, *Manager) error{
		"backup":  func(ctx context.Context, m *Manager) error { return m.backupOnce(ctx) },
		"erasure": func(ctx context.Context, m *Manager) error { return m.RecordErasure(ctx, "id", []byte("x")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := fresh(t, bucketConfig(t), Timing{LeaseTTL: time.Second, LeaseRenew: time.Hour})
			m := a.manager()
			done := make(chan error, 1)
			go func() { done <- m.KeepLease(t.Context()) }()
			time.Sleep(2500 * time.Millisecond)
			b := newLease(a.session.bucket, openDir(t), time.Minute)
			require.NoError(t, b.acquire(t.Context()))
			require.ErrorIs(t, find(t.Context(), m), ErrLeaseLost)
			select {
			case err := <-done:
				require.ErrorIs(t, err, ErrLeaseLost)
			case <-time.After(5 * time.Second):
				t.Fatal("nobody told the supervisor")
			}
			require.ErrorIs(t, find(t.Context(), m), ErrLeaseLost, "it stays lost")
		})
	}
}

func TestErasuresMadeDuringAnOutageReachTheBucket(t *testing.T) {
	t.Parallel()
	proxy, cfg := newProxy(t, bucketConfig(t))
	a := fresh(t, cfg, Timing{LeaseRenew: 200 * time.Millisecond})
	m := a.manager()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runWithLease(ctx, m, a) }()
	require.Eventually(t, func() bool { return m.Status().State == StateOK }, 20*time.Second, 20*time.Millisecond)

	proxy.Cut(true)
	require.Error(t, m.RecordErasure(ctx, "one", []byte("one")))
	a.pending.add("one")
	proxy.Cut(false)
	stored := func() bool {
		left, err := a.pending.PendingBucketErasures(ctx)
		return err == nil && len(left) == 0
	}
	require.Eventually(t, stored, 10*time.Second, 20*time.Millisecond, "without waiting for a backup")
	cancel()
	require.NoError(t, <-done)

	// And before every backup, for one that no heartbeat has seen.
	a.pending.add("two")
	_, err := m.backup(t.Context())
	require.NoError(t, err)
	assert.True(t, stored())
	names, err := a.session.bucket.listErasures(t.Context())
	require.NoError(t, err)
	assert.Len(t, names, 2)
}

func TestBackupFailsWhenAcceptedEventsCannotBeStored(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	a.flushErr = errors.New("ClickHouse is away")
	_, err := a.manager().backup(t.Context())
	require.ErrorIs(t, err, a.flushErr)
	found, err := a.session.look(t.Context())
	require.NoError(t, err)
	assert.Empty(t, found.complete)
	assert.Empty(t, found.unfinished)
}

func TestSlowListingGivesUpAndLetsWritesGoOn(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	a.insert(t.Context(), t, 0, 1000)
	m := a.manager()
	m.events.maxHold = time.Millisecond
	_, err := m.backup(t.Context())
	require.ErrorIs(t, err, errHeldTooLong)
	quick, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	a.insert(quick, t, 1000, 1)
	found, err := a.session.look(t.Context())
	require.NoError(t, err)
	// Files that ClickHouse still wrote while it was cancelled may be left, for
	// retention to remove.
	assert.Empty(t, found.complete)

	m.events.maxHold = maxHold
	made, err := m.backup(t.Context())
	require.NoError(t, err, "the next attempt works")
	found, err = a.session.look(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{made.ID}, found.complete)
}

// Somebody who asks for a backup and waits may switch the machine off after it.
func TestRequestDuringABackupGetsItsOwn(t *testing.T) {
	t.Parallel()
	a := fresh(t, bucketConfig(t), Timing{})
	m := a.manager()
	asked := false
	m.opts.Failpoint = func(name string) {
		if name == "backup-after-events" && !asked {
			asked = true
			assert.NoError(t, m.Start())
			assert.NoError(t, m.Start())
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runWithLease(ctx, m, a) }()
	require.Eventually(t, func() bool { s := m.Status(); return !s.Running && s.LastBackup != "" }, 20*time.Second, time.Millisecond)
	found, err := a.session.look(ctx)
	require.NoError(t, err)
	assert.Len(t, found.complete, 2)
	cancel()
	require.NoError(t, <-done)
}

func isErasure(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+erasuresKey)
}

// A conditional write can fail without anybody else having written the object.
func TestErasureCountsAsStoredOnlyWhenTheBucketHasIt(t *testing.T) {
	t.Parallel()
	proxy, cfg := newProxy(t, bucketConfig(t))
	a := fresh(t, cfg, Timing{})
	m := a.manager()
	var mode atomic.Int64
	mode.Store(backuptest.Conflict)
	proxy.Set(func(r *http.Request) int {
		if isErasure(r) {
			return int(mode.Load())
		}
		return backuptest.Pass
	})
	a.pending.add("one")
	require.ErrorIs(t, m.RecordErasure(t.Context(), "one", []byte("one")), errConditionFailed)
	require.ErrorIs(t, m.storeErasures(t.Context()), errConditionFailed)
	assert.Len(t, a.pending.bodies, 1)

	mode.Store(backuptest.LoseAnswer) // it arrives, and the attempts after it find it there
	_ = m.RecordErasure(t.Context(), "one", []byte("one"))
	mode.Store(backuptest.Pass)
	require.ErrorIs(t, m.RecordErasure(t.Context(), "one", []byte("other")), errConditionFailed)
	require.NoError(t, m.storeErasures(t.Context()))
	assert.Empty(t, a.pending.bodies)
	obj, err := a.session.bucket.get(t.Context(), erasuresKey+"one")
	require.NoError(t, err)
	assert.Equal(t, "one", string(obj.body))
}

func TestErasureBacklogDoesNotHideALostLease(t *testing.T) {
	t.Parallel()
	takeOver := func(t *testing.T, a *node) {
		t.Helper()
		thief := newLease(a.session.bucket, openDir(t), time.Minute)
		require.Eventually(t, func() bool {
			doc, etag, _, err := thief.read(t.Context())
			return err == nil && thief.write(t.Context(), doc.Epoch+1, etag, false) == nil
		}, 5*time.Second, time.Millisecond)
	}
	for name, test := range map[string]struct {
		answer func(r *http.Request)
		find   func(t *testing.T, m *Manager)
		renew  time.Duration
	}{
		"found by the next heartbeat": {
			renew:  400 * time.Millisecond,
			answer: func(*http.Request) { time.Sleep(50 * time.Millisecond) },
			find:   func(*testing.T, *Manager) {},
		},
		"found by somebody else during a write that hangs": {
			renew: 4 * time.Second,
			answer: func(r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			},
			find: func(t *testing.T, m *Manager) {
				t.Helper()
				require.ErrorIs(t, m.opts.Session.lease.renew(t.Context()), ErrLeaseLost)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			proxy, cfg := newProxy(t, bucketConfig(t))
			a := fresh(t, cfg, Timing{LeaseRenew: test.renew})
			for i := range 200 {
				a.pending.add(strconv.Itoa(i))
			}
			began := make(chan struct{}, 1000)
			proxy.Set(func(r *http.Request) int {
				if isErasure(r) {
					began <- struct{}{}
					test.answer(r)
				}
				return backuptest.Pass
			})
			m := a.manager()
			done := make(chan error, 1)
			go func() { done <- m.KeepLease(t.Context()) }()
			<-began
			takeOver(t, a)
			test.find(t, m)
			select {
			case err := <-done:
				require.ErrorIs(t, err, ErrLeaseLost)
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("the backlog went first")
			}
			assert.NotEmpty(t, a.pending.bodies)
		})
	}
}
