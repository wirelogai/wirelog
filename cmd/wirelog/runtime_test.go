//go:build runtimetest

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wirelog/internal/backup"
	"wirelog/internal/backup/backuptest"
	"wirelog/internal/config"
	"wirelog/internal/secret"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPassword = "throwaway-password"

func TestMain(m *testing.M) {
	nextPort.Store(20_000)
	// Renewals are rare, so that something else can find a lost lease first.
	for name, value := range map[string]string{"LEASE_TTL": "6s", "LEASE_RENEW": "4s", "RECONNECT": "1s"} {
		_ = os.Setenv("WIRELOG_TEST_"+name, value)
	}
	_ = os.Setenv("WIRELOG_ADMIN_PASSWORD", testPassword) // for the routes under /test/
	os.Exit(m.Run())
}

// nextPort stays below the ports that the system hands out, so nobody else in
// the test container takes one between two servers.
//
//nolint:gochecknoglobals // shared by all tests
var nextPort atomic.Int32

// wirelog is a whole server in this process, with its own ClickHouse.
type wirelog struct {
	*http.Client

	url  string
	stop context.CancelFunc
	done chan error
	key  string
	dir  string
	id   string
}

func bucketAt(address string) *backup.BucketConfig {
	return &backup.BucketConfig{URL: address, KeyID: backuptest.Key, KeySecret: backuptest.Secret, Region: backuptest.Region}
}

func testBucketURL(t *testing.T) string {
	t.Helper()
	return backuptest.URL(t) + strings.ToLower(t.Name()) + "/"
}

// launch starts a server on dir. address is the bucket's, or empty.
func launch(t *testing.T, dir, address string, change ...func(*supervisor)) *wirelog {
	t.Helper()
	port := int(nextPort.Add(1))
	cfg := &config.Config{
		AdminPassword: testPassword, DataDir: dir, Host: "127.0.0.1", Port: port, BufferMaxSize: 1000, BufferFlushMs: 100,
		BackupInterval: time.Hour, BackupRetain: 30 * 24 * time.Hour, ClickHouseMemoryMB: 1024,
	}
	if address != "" {
		cfg.Bucket = bucketAt(address)
	}
	s := newSupervisor(cfg, secret.NewRedactor(cfg.Secrets()...))
	for _, c := range change {
		c(s)
	}
	ctx, stop := context.WithCancel(context.Background())
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	w := &wirelog{
		Client: &http.Client{Jar: jar, Timeout: 30 * time.Second}, url: fmt.Sprintf("http://127.0.0.1:%d", port),
		stop: stop, done: make(chan error, 1), dir: dir,
	}
	go func() {
		w.done <- s.run(ctx)
		close(w.done)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-w.done: // or its files change while the test removes them
		case <-time.After(time.Minute):
			t.Error("it did not stop")
		}
	})
	return w
}

func start(t *testing.T, dir, address string, change ...func(*supervisor)) *wirelog {
	t.Helper()
	w := launch(t, dir, address, change...)
	require.NoError(t, w.ready(t))
	return w
}

// ready waits until the server serves and signs in, or returns why it ended.
func (w *wirelog) ready(t *testing.T) error {
	t.Helper()
	for range 1200 {
		select {
		case err := <-w.done:
			return fmt.Errorf("it ended: %w", err)
		case <-time.After(50 * time.Millisecond):
		}
		status, _ := w.call(t, http.MethodGet, "/readyz", "")
		if status == http.StatusOK {
			form := strings.NewReader(url.Values{"password": {testPassword}}.Encode())
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.url+"/login", form)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, err := w.Do(req)
			require.NoError(t, err)
			return resp.Body.Close()
		}
	}
	t.Fatal("it did not get ready")
	return nil
}

// ends waits for the server to end and returns why.
func (w *wirelog) ends(t *testing.T, within time.Duration) error {
	t.Helper()
	select {
	case err := <-w.done:
		return err
	case <-time.After(within):
		t.Fatal("it is still running")
		return nil
	}
}

func (w *wirelog) close(t *testing.T) {
	t.Helper()
	w.stop()
	require.NoError(t, w.ends(t, time.Minute))
}

func (w *wirelog) call(t *testing.T, method, path, body string) (status int, answer string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, w.url+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if w.key != "" {
		req.Header.Set("X-Api-Key", w.key)
	}
	resp, err := w.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err.Error()
	}
	return resp.StatusCode, string(raw)
}

func (w *wirelog) must(t *testing.T, want int, method, path, body string) string {
	t.Helper()
	status, answer := w.call(t, method, path, body)
	require.Equal(t, want, status, "%s %s: %s", method, path, answer)
	return answer
}

// project makes one and uses its secret key from now on.
func (w *wirelog) project(t *testing.T) {
	t.Helper()
	var made struct {
		ID     string `json:"id"`
		Secret string `json:"secret_key"`
	}
	require.NoError(t, json.Unmarshal([]byte(w.must(t, http.StatusCreated, http.MethodPost, "/api/projects", `{"name":"P"}`)), &made))
	w.id, w.key = made.ID, made.Secret
}

func (w *wirelog) track(t *testing.T, users ...string) {
	t.Helper()
	for _, user := range users {
		w.must(t, http.StatusOK, http.MethodPost, "/track", `{"event_type":"e","user_id":"`+user+`"}`)
	}
}

// users returns whose events the server holds.
// sql reads one text column straight from ClickHouse.
func (w *wirelog) sql(t *testing.T, text string) []string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, w.url+"/test/query?sql="+url.QueryEscape(text), http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testPassword)
	resp, err := w.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out []string
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out
}

func (w *wirelog) users(t *testing.T) []string {
	t.Helper()
	var out struct {
		Rows []struct {
			User string `json:"user_id"`
		} `json:"rows"`
	}
	answer := w.must(t, http.StatusOK, http.MethodPost, "/query", `{"q":"* | last 30d | count by user_id | top 100","format":"json"}`)
	require.NoError(t, json.Unmarshal([]byte(answer), &out))
	names := make([]string, 0, len(out.Rows))
	for _, row := range out.Rows {
		names = append(names, row.User)
	}
	return names
}

func (w *wirelog) backupStatus(t *testing.T) backup.Status {
	t.Helper()
	var s backup.Status
	require.NoError(t, json.Unmarshal([]byte(w.must(t, http.StatusOK, http.MethodGet, "/api/instance/backup", "")), &s))
	return s
}

func (w *wirelog) firstBackup(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return w.backupStatus(t).State == backup.StateOK }, 30*time.Second, 50*time.Millisecond)
}

func (w *wirelog) backUp(t *testing.T) {
	t.Helper()
	w.firstBackup(t)
	before := w.backupStatus(t).LastBackup
	w.must(t, http.StatusAccepted, http.MethodPost, "/api/instance/backup", "")
	require.Eventually(t, func() bool {
		s := w.backupStatus(t)
		require.Empty(t, s.Error)
		return !s.Running && s.LastBackup != before
	}, 30*time.Second, 20*time.Millisecond)
}

// elsewhere restores the bucket on an empty disk, once the claim of the last
// server has run out, and uses the same project.
func elsewhere(t *testing.T, w *wirelog, address string) *wirelog {
	t.Helper()
	dir := t.TempDir()
	for {
		other := launch(t, dir, address)
		err := other.ready(t)
		if err == nil {
			other.key, other.id = w.key, w.id
			return other
		}
		require.ErrorContains(t, err, "another WireLog container is using this bucket")
		time.Sleep(time.Second)
	}
}

func TestServerThatWasReplacedStopsWhenItsBucketReturns(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	proxy, through := backuptest.NewProxy(t, address)
	a := start(t, t.TempDir(), through)
	a.project(t)
	a.backUp(t)
	proxy.Cut(true)
	b := elsewhere(t, a, address) // after refusals until the lease ran out
	proxy.Cut(false)
	_, _ = a.call(t, http.MethodPost, "/api/instance/backup", "")
	require.ErrorIs(t, a.ends(t, 15*time.Second), backup.ErrLeaseLost)
	b.track(t, "u")
	b.close(t)
}

func TestBackupHoldsEverythingAcceptedBeforeIt(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	slow := func(s *supervisor) { s.cfg.BufferFlushMs, s.cfg.BufferMaxSize = 600_000, 100_000 }
	a := start(t, t.TempDir(), address, slow)
	a.project(t)
	a.firstBackup(t)
	a.track(t, "backed-up")
	a.backUp(t)
	a.track(t, "stopped") // a clean stop stores it, but no backup has it
	assert.Equal(t, []string{"backed-up"}, a.users(t))
	a.close(t)

	b := elsewhere(t, a, address)
	assert.Equal(t, []string{"backed-up"}, b.users(t))
	b.close(t)
	again := start(t, a.dir, "")
	again.key = a.key
	assert.ElementsMatch(t, []string{"backed-up", "stopped"}, again.users(t))
	again.close(t)
}

func TestDamagedDiskIsRefusedAndNotBackedUp(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(t *testing.T, dir string){
		"empty ClickHouse directory": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.RemoveAll(filepath.Join(dir, "clickhouse")))
			require.NoError(t, os.Mkdir(filepath.Join(dir, "clickhouse"), 0o700))
		},
		"no ClickHouse database": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.RemoveAll(filepath.Join(dir, "clickhouse")))
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "clickhouse", "data"), 0o700))
		},
		"a ClickHouse table is gone": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(dir, "clickhouse", "metadata", "wirelog", "events.sql")))
		},
		"a view that fills a table is gone": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(dir, "clickhouse", "metadata", "wirelog", "events_by_user_mv.sql")))
		},
		"zero-byte SQLite file": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.Truncate(filepath.Join(dir, "wirelog.db"), 0))
		},
		"a damaged page in SQLite": func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, "wirelog.db")
			var page, size int64
			require.NoError(t, withSQLite(t.Context(), path, func(db *sql.DB) error {
				return db.QueryRowContext(t.Context(), `SELECT rootpage, (SELECT page_size FROM pragma_page_size())
					FROM sqlite_schema WHERE type = 'index' AND tbl_name = 'gdpr_audit_log' LIMIT 1`).Scan(&page, &size)
			}))
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = file.WriteAt(bytes.Repeat([]byte{0xa5}, int(size)), (page-1)*size)
			require.NoError(t, errors.Join(err, file.Close()))
		},
		"SQLite without tables": func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(dir, "wirelog.db")))
			require.NoError(t, withSQLite(t.Context(), filepath.Join(dir, "wirelog.db"), func(db *sql.DB) error {
				_, err := db.ExecContext(t.Context(), "CREATE TABLE x (a); DROP TABLE x")
				return err
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			address := backuptest.URL(t) + url.PathEscape(strings.ReplaceAll(name, " ", "-")) + "/"
			a := start(t, t.TempDir(), address)
			a.project(t)
			a.track(t, "u")
			a.backUp(t)
			a.close(t)
			for _, file := range []string{"-wal", "-shm"} {
				_ = os.Remove(filepath.Join(a.dir, "wirelog.db"+file))
			}
			damage(t, a.dir)
			for range 2 { // the first refusal must not make the disk look whole
				err := launch(t, a.dir, address).ends(t, time.Minute)
				require.ErrorIs(t, err, errRefused)
				require.ErrorContains(t, err, "the data directory is damaged")
			}
			b := elsewhere(t, a, address)
			assert.Equal(t, []string{"u"}, b.users(t), "the backup is untouched")
			b.close(t)
		})
	}
}

func TestRequestCutOffByAStopIsNotAcknowledged(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir(), "", func(s *supervisor) { s.drainFor = time.Second })
	a.project(t)
	body := []byte(`{"event_type":"e","user_id":"late"}`)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(a.url, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	_, err = fmt.Fprintf(conn, "POST /track HTTP/1.1\r\nHost: x\r\nX-API-Key: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		a.key, len(body), body[:5])
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	a.stop()
	time.Sleep(1200 * time.Millisecond) // the drain is over
	_, _ = conn.Write(body[5:])
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	var answer bytes.Buffer
	_, _ = io.Copy(&answer, conn)
	assert.NotContains(t, answer.String(), " 200 ")
	require.NoError(t, a.ends(t, 30*time.Second))
}

func TestStopDuringAStuckBackupStillReleasesTheBucket(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	proxy, through := backuptest.NewProxy(t, address)
	a := start(t, t.TempDir(), through)
	a.project(t)
	a.track(t, "u")
	a.firstBackup(t)
	stuck := make(chan struct{}, 100)
	proxy.Set(func(r *http.Request) int {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/events/") {
			// Go notices that the client is gone only after the body.
			_, _ = io.Copy(io.Discard, r.Body)
			stuck <- struct{}{}
			<-r.Context().Done()
			return backuptest.Refuse
		}
		return backuptest.Pass
	})
	a.must(t, http.StatusAccepted, http.MethodPost, "/api/instance/backup", "")
	<-stuck
	a.stop()
	_ = a.ends(t, 55*time.Second)
	start(t, t.TempDir(), address).close(t) // at once, without waiting for the lease
}

// What happened between the two halves of a backup, and after the last one.
// A deletion replaces every part of its table, some for each month, and ClickHouse
// holds the replaced ones in memory for a while.
func TestErasuresDoNotPileUpReplacedParts(t *testing.T) {
	t.Parallel()
	// Few parts and much deleting: the work grows with the square of the parts.
	const months, erasures, memoryMB = 144, 12, 512
	w := start(t, t.TempDir(), "", func(s *supervisor) { s.cfg.ClickHouseMemoryMB = memoryMB })
	w.Timeout = 2 * time.Minute
	w.project(t)
	number := func(text string) int {
		n, err := strconv.Atoi(w.sql(t, "SELECT toString("+text+")")[0])
		require.NoError(t, err)
		return n
	}
	events := make([]string, months)
	for i := range events {
		events[i] = fmt.Sprintf(`{"event_type":"e","user_id":"u%d","time":%q}`, i%(erasures+1), time.Now().UTC().AddDate(0, 0, -30*i).Format(time.RFC3339))
	}
	w.must(t, http.StatusOK, http.MethodPost, "/track", `{"events":[`+strings.Join(events, ",")+`]}`)
	require.Eventually(t, func() bool { return number("(SELECT count() FROM events_by_user)") == months }, 30*time.Second, 20*time.Millisecond)
	parts := func(which string) int {
		return number("(SELECT countIf(" + which + ") FROM system.parts WHERE database = currentDatabase())")
	}

	for i := range erasures {
		w.must(t, http.StatusOK, http.MethodDelete, fmt.Sprintf("/api/gdpr/users/u%d", i), "")
		// What a deletion waits for, and what the last one added.
		active := parts("active")
		assert.LessOrEqual(t, parts("NOT active"), max(active+1000, 4*memoryMB)+active, "after %d erasures", i+1)
	}
	assert.Eventually(t, func() bool { return parts("NOT active") == 0 }, 90*time.Second, time.Second, "also when nothing else happens")
}

func TestDeletedDataStaysDeletedAfterARestore(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	proxy, through := backuptest.NewProxy(t, address)
	var between func()
	a := start(t, t.TempDir(), through, func(s *supervisor) {
		s.failpoint = func(name string) {
			if name == "backup-after-events" && between != nil {
				between()
			}
		}
	})
	a.firstBackup(t)
	a.project(t)
	a.track(t, "x")
	doomed := *a
	a.project(t)
	a.track(t, "kept", "between", "outage")
	between = func() {
		a.must(t, http.StatusOK, http.MethodDelete, "/api/gdpr/users/between", "")
		doomed.must(t, http.StatusNoContent, http.MethodDelete, "/api/projects/"+doomed.id, `{"project_name":"P","project_name_confirm":"P"}`)
	}
	a.backUp(t)
	between = nil
	proxy.Cut(true)
	_, _ = a.call(t, http.MethodDelete, "/api/gdpr/users/outage", "")
	proxy.Cut(false)
	time.Sleep(5 * time.Second) // a heartbeat, and no backup
	a.close(t)

	b := elsewhere(t, a, address)
	assert.Equal(t, []string{"kept"}, b.users(t))
	status, _ := b.call(t, http.MethodGet, "/api/projects/"+doomed.id, "")
	assert.Equal(t, http.StatusNotFound, status)
	b.close(t)
}

// ClickHouse once skipped restored rows when it deleted, and said nothing.
// A restore can fail for want of memory, disk or network. The container ends, and
// its next start must be all that it takes.
func TestFailedRestoreSaysWhyAndStartsAgain(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	a := start(t, t.TempDir(), address)
	a.firstBackup(t)
	a.project(t)
	a.track(t, "u")
	a.backUp(t)
	a.close(t)

	proxy, through := backuptest.NewProxy(t, address)
	dir := t.TempDir()
	b := launch(t, dir, through, func(s *supervisor) {
		s.failpoint = func(name string) {
			if name == "restore-after-events" {
				proxy.Cut(true)
			}
		}
	})
	err := b.ready(t)
	require.ErrorContains(t, err, "restore: read erasures made after the backup: the bucket is unreachable")

	proxy.Cut(false)
	time.Sleep(6 * time.Second) // it could not release the bucket either
	b = start(t, dir, through)
	assert.Equal(t, []string{"u"}, b.sql(t, "SELECT user_id FROM events"))
	b.close(t)
}

func TestDeletionsReachRestoredData(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	a := start(t, t.TempDir(), address)
	a.project(t)
	a.track(t, "p")
	doomed := *a
	a.project(t)
	a.track(t, "before", "after", "later", "kept")
	a.must(t, http.StatusOK, http.MethodDelete, "/api/gdpr/users/before", "")
	a.backUp(t)
	a.must(t, http.StatusOK, http.MethodDelete, "/api/gdpr/users/after", "")
	a.close(t)

	b := elsewhere(t, a, address)
	assert.ElementsMatch(t, []string{"kept", "later"}, b.users(t))
	b.must(t, http.StatusOK, http.MethodDelete, "/api/gdpr/users/later", "")
	assert.Equal(t, []string{"kept"}, b.users(t))
	b.must(t, http.StatusNoContent, http.MethodDelete, "/api/projects/"+doomed.id, `{"project_name":"P","project_name_confirm":"P"}`)
	assert.NotContains(t, b.sql(t, "SELECT user_id FROM events"), "p")
	b.close(t)
}

// The start-up table against a real bucket, one disk after another.
func TestDiskMeetsBucket(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	a := start(t, t.TempDir(), "")
	a.project(t)
	a.track(t, "u")
	assert.Equal(t, backup.StateDisabled, a.backupStatus(t).State)
	a.close(t)
	a2 := start(t, a.dir, "http://127.0.0.1:1/bucket/") // unreachable
	assert.Equal(t, backup.StateFailing, a2.backupStatus(t).State)
	a2.close(t)
	a3 := start(t, a.dir, address) // an empty bucket is claimed
	a3.firstBackup(t)

	second := launch(t, t.TempDir(), address)
	require.ErrorContains(t, second.ends(t, time.Minute), "another WireLog container is using this bucket")
	a3.close(t)
	b := elsewhere(t, a, address)
	assert.Equal(t, []string{"u"}, b.users(t))
	b.firstBackup(t)
	b.close(t)
	require.ErrorContains(t, launch(t, a.dir, address).ends(t, time.Minute), "this disk is stale")
	stranger := start(t, t.TempDir(), "")
	stranger.close(t)
	require.ErrorContains(t, launch(t, stranger.dir, address).ends(t, time.Minute), "belongs to another WireLog instance")
	require.ErrorContains(t, launch(t, t.TempDir(), "http://127.0.0.1:1/bucket/").ends(t, time.Minute), "cannot tell whether there is data to restore")
}
