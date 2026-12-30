package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"wirelog/internal/app"
	"wirelog/internal/gate"
	"wirelog/internal/retention"
	"wirelog/internal/service"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// userTables are the tables whose rows name a user.
func userTables() []string {
	return []string{"events", "events_by_user", "choice_exposures", "device_user_map", "user_profiles"}
}

// storeUser gives a user one row in every table.
func storeUser(t *testing.T, deps *testDeps, projectID, userID string) {
	t.Helper()
	storeEvents(t, deps, service.EnrichedEvent{
		ProjectID: projectID, InsertID: uuid.NewString(), EventType: "seen",
		UserID: userID, DeviceID: "device-" + userID, SessionID: "session-" + userID,
		UserProperties: map[string]string{"plan": "pro"},
	})
	insertTestChoiceExposure(t, deps, projectID, "exposure-"+userID, userID, time.Now())
	requireUserStored(t, deps, projectID, userID, 1, userTables()...)
}

// restoreUser adds rows as a restore does: with the time they were first stored.
func restoreUser(t *testing.T, deps *testDeps, projectID, userID string) {
	t.Helper()
	for _, statement := range []string{
		`INSERT INTO events (project_id, insert_id, event_type, user_id, device_id, session_id, time, _server_time)
			SELECT $1, 'restored', 'seen', $2, 'device-' || $2, 'session-' || $2, now64(3) - 60, now64(3) - 60`,
		`INSERT INTO device_user_map (project_id, device_id, user_id, updated_at) SELECT $1, 'device-' || $2, $2, now64(3) - 60`,
		`INSERT INTO user_profiles (project_id, user_id, user_properties, first_seen, last_seen, updated_at)
			SELECT $1, $2, map('plan', 'pro'), now64(3) - 60, now64(3) - 60, now64(3) - 60`,
	} {
		require.NoError(t, deps.CH.Exec(t.Context(), statement, projectID, userID))
	}
	requireUserStored(t, deps, projectID, userID, 1, "events", "events_by_user", "device_user_map", "user_profiles")
}

func TestErasure(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	storeUser(t, deps, project.ID, "erased")
	storeUser(t, deps, project.ID, "kept")
	storeUser(t, deps, other.ID, "erased")
	// Accepted but not yet written.
	requireStatus(t, track(t, deps, project.PublicKey, `{"event_type":"late","user_id":"erased"}`), http.StatusOK)

	requireStatus(t, send(t, deps, http.MethodDelete, "/api/gdpr/users/erased", "", withKey(project.SecretKey)), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))

	requireUserStored(t, deps, project.ID, "erased", 0, userTables()...)
	requireUserStored(t, deps, project.ID, "kept", 1, userTables()...)
	requireUserStored(t, deps, other.ID, "erased", 1, userTables()...)
	requireStored(t, deps, project.ID, 1, "sessions_agg")
	requireStored(t, deps, other.ID, 1, "sessions_agg")

	erasures, err := service.ErasuresSince(t.Context(), deps.DB, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, erasures, 1)
	assert.Equal(t, "erased", erasures[0].UserID)
	assert.Equal(t, project.ID, erasures[0].ProjectID)
	assert.NotNil(t, erasures[0].CompletedAt)
}

// User IDs are often addresses or paths, which clients escape differently.
func TestUserIDsInPaths(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	for path, userID := range map[string]string{
		"user%40example.com": "user@example.com",
		"user@example.com":   "user@example.com",
		"org%2F1":            "org/1",
		"abc%3Fx":            "abc?x",
		"a+b":                "a+b",
		"a%2Bb":              "a+b",
		"a%20b":              "a b",
		"100%25":             "100%",
		"%2540":              "%40",
		"%252F%2F":           "%2F/",
	} {
		storeUser(t, deps, project.ID, userID)
		storeUser(t, deps, project.ID, path+"-other")
		export := send(t, deps, http.MethodGet, "/api/gdpr/users/"+path+"/export", "", withKey(project.SecretKey))
		var exported map[string]any
		require.NoError(t, json.NewDecoder(export.Body).Decode(&exported), path)
		assert.Equal(t, userID, exported["user_id"], path)

		erased := send(t, deps, http.MethodDelete, "/api/gdpr/users/"+path, "", withKey(project.SecretKey))
		answer := decodeBody[map[string]any](t, erased, http.StatusOK)
		assert.Equal(t, "deleted", answer["status"], path)
		assert.EqualValues(t, 3, answer["count"], path) // an event, a device and a profile
		requireUserStored(t, deps, project.ID, userID, 0, userTables()...)
		requireUserStored(t, deps, project.ID, path+"-other", 1, userTables()...)
	}
}

// awkwardIDs are IDs that ClickHouse or its driver could read as something else.
func awkwardIDs() []string {
	return []string{
		`CORP\bob`, `CORP\nick`, `CORP\tom`, `\x76ictim`, `trailing\`, `it's`, `\'`, `"`, "tab\there", "new\nline", "a\rb", `\N`, `']`, "ünï",
	}
}

func TestAwkwardIDs(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "victim")
	storeUser(t, deps, project.ID, "CORP\bob") // with a backspace, which the ID below could be read as
	for i, id := range awkwardIDs() {
		user, session := id, "session-"+id
		requireStatus(t, send(t, deps, http.MethodPost, "/identify", string(mustJSON(t, map[string]any{
			"user_id": user, "device_id": "device-" + id, "user_properties": map[string]any{"n": i},
		})), withKey(project.PublicKey)), http.StatusOK)
		requireStatus(t, track(t, deps, project.PublicKey, string(mustJSON(t, map[string]any{
			"event_type": "seen", "user_id": user, "session_id": session, "device_id": "device-" + id,
		}))), http.StatusOK)
		require.NoError(t, deps.Buffer.Flush(t.Context()))
		var properties map[string]string
		require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT user_properties FROM user_profiles FINAL WHERE project_id = ? AND user_id = ?",
			project.ID, user).Scan(&properties))
		assert.Equal(t, map[string]string{"n": strconv.Itoa(i)}, properties, "%q", id)

		path := "/api/gdpr/users/" + url.PathEscape(user)
		export := send(t, deps, http.MethodGet, path+"/export", "", withKey(project.SecretKey))
		assert.Equal(t, http.StatusOK, export.Code, "%q", id)
		for line := range strings.Lines(export.Body.String()) {
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			assert.Equal(t, user, row["user_id"])
		}
		erased := send(t, deps, http.MethodDelete, path, "", withKey(project.SecretKey))
		if assert.Equal(t, http.StatusOK, erased.Code, "%q", id) {
			assert.EqualValues(t, 3, decodeBody[map[string]any](t, erased, http.StatusOK)["count"], "%q", id)
		}
	}
	requireStored(t, deps, project.ID, 2, "events", "user_profiles", "sessions_agg")
	requireStatus(t, send(t, deps, http.MethodDelete, "/api/gdpr/users/victim", "", withKey(project.SecretKey)), http.StatusOK)
}

func TestUnknownUserIsNotReportedAsDone(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	erased := send(t, deps, http.MethodDelete, "/api/gdpr/users/nobody", "", withKey(project.SecretKey))
	assert.Equal(t, map[string]any{"status": "nothing_found", "count": 0.0}, decodeBody[map[string]any](t, erased, http.StatusOK))
	exported := send(t, deps, http.MethodGet, "/api/gdpr/users/nobody/export", "", withKey(project.SecretKey))
	assert.EqualValues(t, 0, decodeBody[map[string]any](t, exported, http.StatusNotFound)["count"])
}

func TestExport(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "exported")
	rec := send(t, deps, http.MethodGet, "/api/gdpr/users/exported/export", "", withKey(project.SecretKey))
	requireStatus(t, rec, http.StatusOK)
	assert.Equal(t, "application/x-ndjson", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Body.String(), `"user_id":"exported"`)
	assert.Equal(t, 1, countRows(t, deps, "gdpr_audit_log", project.ID))
}

// Older versions and imports stored numbers that JSON cannot hold.
func TestExport_NumbersThatJSONCannotHold(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	require.NoError(t, deps.CH.Exec(t.Context(), `
		INSERT INTO events (project_id, insert_id, event_type, user_id, time, event_properties, event_properties_num)
		VALUES (?, 'old', 'seen', 'u', now64(3), map('a', 'nan', 'b', '2'), map('a', nan, 'b', 2, 'c', inf))
	`, project.ID))
	rec := send(t, deps, http.MethodGet, "/api/gdpr/users/u/export", "", withKey(project.SecretKey))
	event := decodeBody[map[string]any](t, rec, http.StatusOK)
	assert.Equal(t, map[string]any{"a": "nan", "b": "2"}, event["event_properties"])
	assert.Equal(t, map[string]any{"b": 2.0}, event["event_properties_num"])
}

func TestExport_OutlastsServerWriteTimeout(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "slow-export")
	storeUser(t, deps, project.ID, "exported")

	server := httptest.NewUnstartedServer(deps)
	server.Config.WriteTimeout = time.Nanosecond
	server.Start()
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/gdpr/users/exported/export", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", project.SecretKey)
	res, err := server.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"user_id":"exported"`)
}

// After a restore, erasures made since the backup began are applied again.
func TestErasure_AppliedAgainAfterRestore(t *testing.T) {
	deps := setupDeps(t)
	ctx := t.Context()
	project := createTestProject(t, deps, "Test Project")
	backupStarted := time.Now()
	storeUser(t, deps, project.ID, "erased")
	_, err := deps.Erasures.Erase(ctx, project.ID, "erased")
	require.NoError(t, err)

	// Rows restored from the backup keep the time they were first stored.
	require.NoError(t, deps.CH.Exec(ctx, `
		INSERT INTO events (project_id, insert_id, event_type, user_id, session_id, time, _server_time)
		VALUES (?, 'restored', 'seen', 'erased', 'old-session', now64(3) - 60, now64(3) - 60)
	`, project.ID))
	requireUserStored(t, deps, project.ID, "erased", 1, "events", "events_by_user")
	time.Sleep(1100 * time.Millisecond) // _server_time may only have second precision
	storeEvents(t, deps, service.EnrichedEvent{
		ProjectID: project.ID, InsertID: "returned", EventType: "back", UserID: "erased", SessionID: "new-session",
	})

	erasures, err := service.ErasuresSince(ctx, deps.DB, backupStarted)
	require.NoError(t, err)
	require.Len(t, erasures, 1)
	require.NoError(t, service.ApplyErasure(ctx, deps.CH, &erasures[0], erasures[0].RequestedAt))

	left := execQuery(t, deps, project.SecretKey, "* | last 1h | list")
	require.Len(t, left.Rows, 1, "only what was stored after the erasure stays")
	assert.Equal(t, "back", left.Rows[0]["event_type"])
	requireStored(t, deps, project.ID, 1, "sessions_agg")

	older, err := service.ErasuresSince(ctx, deps.DB, time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Empty(t, older, "a later backup already lacks the user")
}

// Sessions are looked up 5,000 at a time. The last page must go as well.
func TestErasure_DeletesEveryPageOfSessions(t *testing.T) {
	deps := setupDeps(t)
	ctx := t.Context()
	project := createTestProject(t, deps, "Test Project")
	require.NoError(t, deps.CH.Exec(ctx, `
		INSERT INTO events (project_id, insert_id, event_type, user_id, session_id, time, _server_time)
		SELECT ?, toString(number), 'seen', if(number < 10001, 'erased', 'kept'), concat('s', toString(number)), now64(3) - 60, now64(3) - 60
		FROM numbers(10003)
	`, project.ID))
	requireStored(t, deps, project.ID, 10_003, "events", "events_by_user", "sessions_agg")

	_, err := deps.Erasures.Erase(ctx, project.ID, "erased")
	require.NoError(t, err)
	requireStored(t, deps, project.ID, 2, "events", "events_by_user", "sessions_agg")
}

func TestErasure_InterruptedIsRetriedBySweep(t *testing.T) {
	deps := setupDeps(t)
	ctx := t.Context()
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "pending")
	_, err := deps.DB.ExecContext(ctx, `
		INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at) VALUES ('1', $1, 'erasure', 'pending', $2)
	`, project.ID, time.Now().UnixMilli()+1)
	require.NoError(t, err)

	deps.Retention.Sweep(ctx)

	requireUserStored(t, deps, project.ID, "pending", 0, userTables()...)
	var pending int
	require.NoError(t, deps.DB.QueryRowContext(ctx, "SELECT count(*) FROM gdpr_audit_log WHERE completed_at IS NULL").Scan(&pending))
	assert.Zero(t, pending)
}

// What a browser sent before its user signed in is theirs, as queries count it.
func TestErasure_CoversTheUsersDevices(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	// The same device in another project says nothing about whose it is here.
	defer func() {
		assert.Equal(t, map[string]int{"mallory": 1}, eventsPerUser(t, deps, other.SecretKey))
	}()
	event := func(kind, user, device, session string) service.EnrichedEvent {
		return service.EnrichedEvent{ProjectID: project.ID, InsertID: uuid.NewString(), EventType: kind, UserID: user, DeviceID: device, SessionID: session}
	}
	storeEvents(t, deps, event("before", "", "laptop", "s1"), event("before", "", "shared", "s2"), event("other", "", "elsewhere", "s3"))
	for _, link := range [][2]string{{"earlier", "shared"}, {"alice", "laptop"}, {"alice", "shared"}, {"alice", "sold"}, {"bob", "sold"}} {
		require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"`+link[0]+`","device_id":"`+link[1]+`"}`))
		time.Sleep(2 * time.Millisecond) // the later link counts
	}
	storeEvents(t, deps, event("signed in", "alice", "laptop", "s4"), event("bob's", "", "sold", "s5"))
	require.Equal(t, http.StatusOK, identify(t, deps, other.PublicKey, `{"user_id":"mallory","device_id":"laptop"}`))
	storeEvents(t, deps, service.EnrichedEvent{ProjectID: other.ID, InsertID: "m", EventType: "seen", DeviceID: "laptop", SessionID: "m"})
	assert.Equal(t, map[string]int{"alice": 3, "bob": 1, "elsewhere": 1}, eventsPerUser(t, deps, project.SecretKey), "queries, exports, and erasures agree")

	export := send(t, deps, http.MethodGet, "/api/gdpr/users/alice/export", "", withKey(project.SecretKey))
	requireStatus(t, export, http.StatusOK)
	records := map[string]int{}
	for line := range strings.Lines(export.Body.String()) {
		var row map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		records[row["record"].(string)]++
	}
	assert.Equal(t, map[string]int{"profile": 1, "device": 2, "event": 3}, records)

	erased := send(t, deps, http.MethodDelete, "/api/gdpr/users/alice", "", withKey(project.SecretKey))
	assert.EqualValues(t, 6, decodeBody[map[string]any](t, erased, http.StatusOK)["count"])
	assert.Equal(t, map[string]int{"bob": 1, "elsewhere": 1}, eventsPerUser(t, deps, project.SecretKey))
	var left, links []string
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT arraySort(groupArray(event_type)) FROM events_by_user WHERE project_id = ?", project.ID).Scan(&left))
	assert.Equal(t, []string{"bob's", "other"}, left)
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT groupArray(device_id || ' ' || user_id) FROM device_user_map WHERE project_id = ?", project.ID).Scan(&links))
	assert.Equal(t, []string{"sold bob"}, links, "a device does not go back to its earlier user")
	requireStored(t, deps, project.ID, 2, "sessions_agg", "events")
}

// eventsPerUser asks the query API whose events there are.
func eventsPerUser(t *testing.T, deps *testDeps, key string) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for _, row := range execQuery(t, deps, key, "* | last 1h | count by distinct_id").Rows {
		counts[fmt.Sprint(row["distinct_id"])] = int(row["count"].(float64))
	}
	return counts
}

func TestUserRoutes_Limits(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	for _, request := range [][2]string{{http.MethodGet, "/api/gdpr/users//export"}, {http.MethodDelete, "/api/gdpr/users/"}} {
		assert.NotEqual(t, http.StatusOK, send(t, deps, request[0], request[1], "", withKey(project.SecretKey)).Code)
	}
	var limited *httptest.ResponseRecorder
	for range 130 { // 60 a minute, and a minute may end meanwhile
		limited = send(t, deps, http.MethodDelete, "/api/gdpr/users/nobody", "", withKey(project.SecretKey))
		if limited.Code == http.StatusTooManyRequests {
			break
		}
	}
	requireStatus(t, limited, http.StatusTooManyRequests)
	assert.NotEmpty(t, limited.Header().Get("Retry-After"))
	requireStatus(t, send(t, deps, http.MethodGet, "/api/gdpr/users/nobody/export", "", withKey(other.SecretKey)), http.StatusNotFound)
	assert.Zero(t, countRows(t, deps, "gdpr_audit_log", project.ID), "nobody is not worth a record")
	assert.Zero(t, countRows(t, deps, "gdpr_audit_log", other.ID))
}

// countDeletions asks the log: ClickHouse forgets all but the last mutations.
func countDeletions(t *testing.T, deps *testDeps) int {
	t.Helper()
	require.NoError(t, deps.CH.Exec(t.Context(), "SYSTEM FLUSH LOGS query_log"))
	var n uint64
	require.NoError(t, deps.CH.QueryRow(t.Context(), `
		SELECT count() FROM system.query_log
		WHERE current_database = currentDatabase() AND type != 'QueryStart' AND startsWith(query, 'DELETE FROM')`).Scan(&n))
	return int(n)
}

// Each deletion makes ClickHouse copy the list of files of every part of a table,
// so erasures that wait share one for each table.
const deletionsPerBatch = 7

func TestErasure_PendingOnesShareTheirDeletions(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	storeUser(t, deps, project.ID, "kept")
	restoreUser(t, deps, other.ID, "u1")
	const users = 12
	for i := range users {
		user := fmt.Sprintf("u%d", i)
		restoreUser(t, deps, project.ID, user)
		_, err := deps.DB.ExecContext(t.Context(), `INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at) VALUES ($1, $2, 'erasure', $1, $3)`,
			user, project.ID, time.Now().Add(-time.Duration(30-i)*time.Second).UnixMilli())
		require.NoError(t, err)
	}
	storeEvents(t, deps, service.EnrichedEvent{ProjectID: project.ID, InsertID: "returned", EventType: "back", UserID: "u2", SessionID: "new"})

	before := countDeletions(t, deps)
	require.NoError(t, deps.Erasures.RetryPending(t.Context()))
	deletions := countDeletions(t, deps) - before
	assert.Positive(t, deletions)
	assert.LessOrEqual(t, deletions, deletionsPerBatch)
	assert.Equal(t, map[string]int{"kept": 1, "u2": 1}, eventsPerUser(t, deps, project.SecretKey), "what came after an erasure stays")
	requireStored(t, deps, project.ID, 2, "sessions_agg")
	requireUserStored(t, deps, project.ID, "kept", 1, userTables()...)
	requireUserStored(t, deps, other.ID, "u1", 1, "events", "events_by_user", "device_user_map", "user_profiles")
	left, err := service.ErasuresSince(t.Context(), deps.DB, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestErasure_RequestsAtOnceShareTheirDeletions(t *testing.T) {
	deletions := gate.New()
	deps := setupServer(t, func(opts *app.Options) { opts.Gate = deletions })
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "kept")
	const users = 12
	for i := range users {
		storeUser(t, deps, project.ID, fmt.Sprintf("u%d", i))
	}
	before := countDeletions(t, deps)

	release, err := deletions.Hold(t.Context()) // as a backup does
	require.NoError(t, err)
	codes := make(chan int, users)
	for i := range users {
		go func() {
			codes <- send(t, deps, http.MethodDelete, fmt.Sprintf("/api/gdpr/users/u%d", i), "", withKey(project.SecretKey)).Code
		}()
	}
	assert.Eventually(t, func() bool { return countRows(t, deps, "gdpr_audit_log", project.ID) == users }, 30*time.Second, 10*time.Millisecond)
	release()
	for range users {
		assert.Equal(t, http.StatusOK, <-codes)
	}
	assert.LessOrEqual(t, countDeletions(t, deps)-before, 2*deletionsPerBatch, "one may miss the first batch")
	assert.Equal(t, map[string]int{"kept": 1}, eventsPerUser(t, deps, project.SecretKey))
}

func TestErasure_KeepsWhatArrivesWhileItWaits(t *testing.T) {
	deletions := gate.New()
	deps := setupServer(t, func(opts *app.Options) { opts.Gate = deletions })
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "u")
	release, err := deletions.Hold(t.Context())
	require.NoError(t, err)
	code := make(chan int, 1)
	go func() {
		code <- send(t, deps, http.MethodDelete, "/api/gdpr/users/u", "", withKey(project.SecretKey)).Code
	}()
	assert.Eventually(t, func() bool { return countRows(t, deps, "gdpr_audit_log", project.ID) == 1 }, 30*time.Second, time.Millisecond)
	time.Sleep(5 * time.Millisecond) // the erasure counts the millisecond it came in
	_, _, err = service.InsertEvents(t.Context(), deps.CH, []service.EnrichedEvent{{
		ProjectID: project.ID, InsertID: "back", EventType: "back", UserID: "u", SessionID: "new", Time: time.Now().UTC(), ReceivedAt: time.Now().UTC(),
	}})
	require.NoError(t, err)
	release()
	assert.Equal(t, http.StatusOK, <-code)
	assert.Equal(t, map[string]int{"u": 1}, eventsPerUser(t, deps, project.SecretKey))
	requireStored(t, deps, project.ID, 1, "sessions_agg", "events_by_user")
}

// One that ClickHouse refuses must not hold up the others.
func TestErasure_OneFailureLeavesTheOthersAlone(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	restoreUser(t, deps, project.ID, "u")
	for i, erased := range [][2]string{{"not a UUID", "x"}, {project.ID, "u"}} {
		_, err := deps.DB.ExecContext(t.Context(), `INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at) VALUES ($1, $2, 'erasure', $3, $4)`,
			i, erased[0], erased[1], time.Now().UnixMilli())
		require.NoError(t, err)
	}
	require.Error(t, deps.Erasures.RetryPending(t.Context()))
	requireUserStored(t, deps, project.ID, "u", 0, "events", "events_by_user", "device_user_map", "user_profiles")

	restoreUser(t, deps, project.ID, "u")
	require.NoError(t, service.ReapplyErasures(t.Context(), deps.DB, deps.CH, time.Now().Add(-time.Hour), nil), "a restore goes on")
	requireUserStored(t, deps, project.ID, "u", 0, "events", "events_by_user", "device_user_map", "user_profiles")
	left, err := service.ErasuresSince(t.Context(), deps.DB, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, left, 1, "and tries again later")
	assert.Equal(t, "x", left[0].UserID)
}

// What the server received before an erasure may be stored after it. Trying the
// erasure again must find that too, although the event names only a device.
func TestErasure_RetryFindsEventsStoredLate(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "u")
	requireStatus(t, track(t, deps, project.PublicKey, `{"event_type":"waiting","device_id":"device-u"}`), http.StatusOK)
	time.Sleep(2 * time.Millisecond)
	_, err := deps.DB.ExecContext(t.Context(), `INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at) VALUES ('e', $1, 'erasure', 'u', $2)`,
		project.ID, time.Now().UnixMilli())
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	requireStatus(t, track(t, deps, project.PublicKey, `{"event_type":"new","device_id":"device-u"}`), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	requireStored(t, deps, project.ID, 3, "events")

	require.NoError(t, deps.Erasures.RetryPending(t.Context()))
	var left []string
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT groupArray(event_type) FROM events WHERE project_id = ?", project.ID).Scan(&left))
	assert.Equal(t, []string{"new"}, left)
}

// failingConn refuses every statement as ClickHouse does, repeating it.
type failingConn struct{ driver.Conn }

func (failingConn) QueryRow(context.Context, string, ...any) driver.Row { return failingRow{} }

type failingRow struct{ driver.Row }

func (failingRow) Scan(...any) error {
	return &clickhouse.Exception{Code: 241, Message: "while executing DELETE WHERE user_id = 'jane@example.com'"}
}

func TestSweep_LogsNoValues(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	setPolicy(t, deps, project.ID, `{"retention_days":1}`)
	_, err := deps.DB.ExecContext(t.Context(), `INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at) VALUES ('e', $1, 'erasure', 'u', 1)`, project.ID)
	require.NoError(t, err)
	worker := &retention.Worker{
		Projects: deps.Projects, Policies: deps.Policies, CH: failingConn{}, Gate: gate.New(),
		Erasures: service.NewErasureService(deps.DB, failingConn{}, gate.New(), deps.Projects, nil),
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	worker.Sweep(t.Context())
	assert.Contains(t, logged.String(), "retry pending erasures")
	assert.Contains(t, logged.String(), "Retention: project "+project.ID)
	assert.NotContains(t, logged.String(), "jane")
}

func TestSweep_ForgetsOldExports(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	require.NoError(t, deps.Erasures.RecordExport(t.Context(), project.ID, "recent"))
	for _, action := range []string{"export", "erasure"} {
		_, err := deps.DB.ExecContext(t.Context(), `INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at, completed_at) VALUES ($1, $2, $1, 'old', 0, 0)`, action, project.ID)
		require.NoError(t, err)
	}
	deps.Retention.Sweep(t.Context())
	assert.Equal(t, 2, countRows(t, deps, "gdpr_audit_log", project.ID), "the erasure and the recent export")
}

// Subtracting too many days gave a date far ahead, and everything was deleted.
func TestRetention_AnyNumberOfDaysIsSafe(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "kept")
	for _, days := range []int{7305, 7306, 20_811, 20_812, 36_500, 65_536, 1 << 32, math.MaxInt, 0, -1, math.MinInt} {
		require.NoError(t, service.DeleteExpiredEvents(t.Context(), deps.CH, project.ID, days))
		requireUserStored(t, deps, project.ID, "kept", 1, userTables()...)
	}
	key := createAdminKey(t, deps)
	for days, want := range map[int]int{7305: http.StatusOK, 7306: http.StatusBadRequest} {
		requireStatus(t, send(t, deps, http.MethodPut, "/api/admin/policy", `{"retention_days":`+strconv.Itoa(days)+`}`, withKey(key)), want)
	}
}

func TestProjectDeletion_OutlivesItsRequest(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "u")
	gone, hangUp := context.WithCancel(t.Context())
	send(t, deps, http.MethodDelete, "/api/projects/"+project.ID, `{"project_name":"Test Project","project_name_confirm":"Test Project"}`, deps.asAdmin,
		func(r *http.Request) { *r = *r.WithContext(gone); r.Body = &hangUpAfter{r.Body, hangUp} })
	require.Error(t, gone.Err())
	assert.Zero(t, countRows(t, deps, "projects", project.ID))
	requireStored(t, deps, project.ID, 0, append(userTables(), "sessions_agg")...)
}

// hangUpAfter ends the request's context when its body is read.
type hangUpAfter struct {
	io.ReadCloser

	hangUp func()
}

func (h *hangUpAfter) Read(p []byte) (int, error) {
	defer h.hangUp()
	return h.ReadCloser.Read(p)
}

func TestDeleteOrphanedEvents(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	orphan := uuid.NewString()
	storeUser(t, deps, project.ID, "kept")
	storeUser(t, deps, orphan, "orphaned")

	require.NoError(t, service.DeleteOrphanedEvents(t.Context(), deps.DB, deps.CH))

	requireStored(t, deps, orphan, 0, append(userTables(), "sessions_agg")...)
	requireStored(t, deps, project.ID, 1, append(userTables(), "sessions_agg")...)
}
