package tests

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wirelog/internal/app"
	"wirelog/internal/auth"
	"wirelog/internal/chserver"
	"wirelog/internal/config"
	"wirelog/internal/db"
	"wirelog/internal/service"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/require"
)

const (
	testPassword  = "correct horse battery"
	testQueryUser = "wirelog_test_query"
)

//nolint:gochecknoglobals // set by TestMain and read by every test
var (
	testClickHouseDSN string
	testQueryDSN      string
	errClickHouse     error
)

func TestMain(m *testing.M) {
	testClickHouseDSN = os.Getenv("TEST_CLICKHOUSE_URL")
	if testClickHouseDSN == "" {
		testClickHouseDSN = "clickhouse://localhost:9000/default"
	}
	var cleanUp func()
	if testClickHouseDSN == "builtin" {
		cleanUp, errClickHouse = startBuiltin(context.Background())
	} else {
		testQueryDSN, cleanUp, errClickHouse = prepareClickHouse(context.Background())
	}
	code := m.Run()
	cleanUp()
	os.Exit(code)
}

// startBuiltin runs the tests on the ClickHouse that WireLog itself starts, with
// its real configuration and query user. It needs clickhouse on the PATH.
func startBuiltin(ctx context.Context) (stop func(), err error) {
	stop = func() {}
	dir, err := os.MkdirTemp("", "wirelog-tests-")
	if err != nil {
		return stop, err
	}
	server, err := chserver.Start(ctx, &chserver.Config{DataDir: filepath.Join(dir, "clickhouse"), MemoryMB: 2048})
	if err != nil {
		return stop, errors.Join(err, os.RemoveAll(dir))
	}
	testClickHouseDSN, testQueryDSN = server.MainDSN(), server.QueryDSN()
	return func() {
		stopErr := errors.Join(server.Stop(ctx), os.RemoveAll(dir))
		if stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}, nil
}

// prepareClickHouse empties the test database and creates a user with the same
// rights and limits as the one the server's own ClickHouse gives queries.
func prepareClickHouse(ctx context.Context) (queryDSN string, dropUser func(), err error) {
	dropUser = func() {}
	ch, err := db.ConnectClickHouse(ctx, testClickHouseDSN)
	if err != nil {
		return "", dropUser, err
	}
	dsn, err := url.Parse(testClickHouseDSN)
	if err != nil {
		return "", dropUser, err
	}
	database := strings.TrimPrefix(dsn.Path, "/")
	user := testQueryUser + "_" + database
	statements := []string{
		"DROP USER IF EXISTS " + user,
		"CREATE USER " + user + " IDENTIFIED WITH sha256_password BY 'query' SETTINGS readonly = 1, query_plan_optimize_join_order_limit = 0, max_query_size = 2097152," +
			" max_execution_time = 60 MIN 1 MAX 60 CHANGEABLE_IN_READONLY," +
			" use_skip_indexes_if_final CHANGEABLE_IN_READONLY",
		"GRANT SELECT ON " + database + ".* TO " + user, //nolint:unqueryvet // a grant, not a query
	}
	for _, table := range []string{"events", "events_by_user", "device_user_map", "user_profiles", "sessions_agg", "choice_exposures"} {
		statements = append(statements, "TRUNCATE TABLE IF EXISTS "+table)
	}
	for _, statement := range statements {
		err = ch.Exec(ctx, statement)
		if err != nil {
			return "", dropUser, fmt.Errorf("%s: %w", statement, err)
		}
	}
	dsn.User = url.UserPassword(user, "query")
	return dsn.String(), func() {
		dropErr := ch.Exec(ctx, "DROP USER IF EXISTS "+user)
		if dropErr != nil {
			fmt.Fprintln(os.Stderr, dropErr)
		}
	}, nil
}

// testDeps is a running server with an empty relational database.
type testDeps struct {
	*app.App

	Config *config.Config
	admin  *auth.Admin
}

func setupDeps(t *testing.T, change ...func(*config.Config)) *testDeps {
	t.Helper()
	return setupServer(t, func(opts *app.Options) {
		for _, f := range change {
			f(opts.Config)
		}
	})
}

// setupServer starts a server with changed options for one test.
func setupServer(t *testing.T, change func(*app.Options)) *testDeps {
	t.Helper()
	opts := &app.Options{Config: &config.Config{
		AdminPassword: testPassword,
		DataDir:       t.TempDir(),
		BufferMaxSize: 1000,
		BufferFlushMs: int(time.Hour.Milliseconds()), // tests flush themselves
	}}
	if os.Getenv("TEST_SMALL_SERVER") != "" { // every test, with the queries of a small server
		opts.Config.ClickHouseMemoryMB = 512
	}
	change(opts)
	deps := startServer(t, opts)
	t.Cleanup(func() { require.NoError(t, deps.Close(context.Background())) })
	return deps
}

// startServer starts a server that the caller must close.
func startServer(t *testing.T, opts *app.Options) *testDeps {
	t.Helper()
	if errClickHouse != nil {
		if os.Getenv("ALLOW_INTEGRATION_TEST_SKIP") == "1" {
			t.Skipf("ClickHouse not available: %v", errClickHouse)
		}
		t.Fatalf("ClickHouse is required for integration tests: %v", errClickHouse)
	}
	ctx := t.Context()
	opts.ClickHouseDSN, opts.QueryDSN, opts.PolicyTTL = testClickHouseDSN, testQueryDSN, max(opts.PolicyTTL, time.Nanosecond)
	server, err := app.New(ctx, opts)
	require.NoError(t, err)
	sessionKey, err := server.Instance.SessionKey(ctx)
	require.NoError(t, err)
	return &testDeps{App: server, Config: opts.Config, admin: auth.NewAdmin(sessionKey, opts.Config.AdminPassword, server.Instance)}
}

// testProject also has the secret key, which the server shows only once.
type testProject struct {
	*service.Project

	SecretKey string
}

func createTestProject(t *testing.T, deps *testDeps, name string) *testProject {
	t.Helper()
	project, secretKey, err := deps.Projects.Create(t.Context(), name)
	require.NoError(t, err)
	return &testProject{Project: project, SecretKey: secretKey}
}

func createTestToken(t *testing.T, deps *testDeps, project *testProject, scopes ...string) string {
	t.Helper()
	raw, _, err := deps.Tokens.Create(t.Context(), project.ID, strings.Join(scopes, " "), scopes, nil)
	require.NoError(t, err)
	return raw
}

func createAdminKey(t *testing.T, deps *testDeps) string {
	t.Helper()
	key, err := deps.Instance.RotateAdminKey(t.Context())
	require.NoError(t, err)
	return key
}

// withinOneMinute waits for the next minute if this one is about to end, because
// limits are counted by the minute and start again with it.
func withinOneMinute(t *testing.T) {
	t.Helper()
	now := time.Now()
	if next := now.Truncate(time.Minute).Add(time.Minute); next.Sub(now) < 15*time.Second {
		time.Sleep(time.Until(next))
	}
}

// setPolicy stores the instance-wide policy, or a project's when projectID is set.
func setPolicy(t *testing.T, deps *testDeps, projectID, policyJSON string) {
	t.Helper()
	if strings.Contains(policyJSON, "_per_minute") {
		withinOneMinute(t)
	}
	_, err := deps.DB.ExecContext(t.Context(), `
		INSERT INTO policies (project_id, policy, updated_at) VALUES ($1, $2, 0)
		ON CONFLICT (COALESCE(project_id, '')) DO UPDATE SET policy = excluded.policy
	`, sql.NullString{String: projectID, Valid: projectID != ""}, policyJSON)
	require.NoError(t, err)
}

type requestOption func(*http.Request)

func withKey(key string) requestOption { return withHeader("X-Api-Key", key) }

func withHeader(name, value string) requestOption {
	return func(r *http.Request) { r.Header.Set(name, value) }
}

// asAdmin signs the request in as the administrator.
func (d *testDeps) asAdmin(r *http.Request) {
	rec := httptest.NewRecorder()
	d.admin.StartSession(rec, false)
	for _, cookie := range rec.Result().Cookies() {
		r.AddCookie(cookie)
	}
}

// send makes a request with a JSON body, or none when body is empty.
func send(t *testing.T, h http.Handler, method, path, body string, options ...requestOption) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, option := range options {
		option(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decodeBody requires the status and decodes the JSON response.
func decodeBody[T any](t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) T {
	t.Helper()
	require.Equal(t, wantStatus, rec.Code, rec.Body.String())
	var v T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), rec.Body.String())
	return v
}

func requireStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	require.Equal(t, want, rec.Code, rec.Body.String())
}

func track(t *testing.T, h http.Handler, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	return send(t, h, http.MethodPost, "/track", body, withKey(key))
}

// query runs a query and returns the raw response.
func query(t *testing.T, h http.Handler, key, q, format string) *httptest.ResponseRecorder {
	t.Helper()
	return send(t, h, http.MethodPost, "/query", string(mustJSON(t, map[string]string{"q": q, "format": format})), withKey(key))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// countRows counts a project's rows in a relational table.
func countRows(t *testing.T, deps *testDeps, table, projectID string) int {
	t.Helper()
	column := "project_id"
	if table == "projects" {
		column = "id"
	}
	var count int
	err := deps.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table+" WHERE "+column+" = $1", projectID).Scan(&count)
	require.NoError(t, err)
	return count
}

// storeEvents writes events the way the server's buffer does.
func storeEvents(t *testing.T, deps *testDeps, events ...service.EnrichedEvent) {
	t.Helper()
	for i := range events {
		if events[i].Time.IsZero() {
			events[i].Time = time.Now().UTC()
		}
		events[i].ReceivedAt = time.Now().UTC()
	}
	stored, _, err := service.InsertEvents(t.Context(), deps.CH, events)
	require.NoError(t, err)
	require.Len(t, stored, len(events))
	require.NoError(t, deps.Identity.ApplyEvents(t.Context(), stored))
}

// insertTestEvents stores events from different users that share a session.
func insertTestEvents(t *testing.T, deps *testDeps, projectID string, count int, eventType string) {
	t.Helper()
	events := make([]service.EnrichedEvent, count)
	for i := range events {
		events[i] = service.EnrichedEvent{
			ProjectID:       projectID,
			InsertID:        fmt.Sprintf("test-insert-%s-%d", eventType, i),
			EventType:       eventType,
			UserID:          fmt.Sprintf("user-%d", i),
			DeviceID:        "dev-1",
			SessionID:       "sess-1",
			EventProperties: map[string]string{"page": fmt.Sprintf("/page-%d", i)},
			Browser:         "Chrome",
			OS:              "macOS",
		}
	}
	storeEvents(t, deps, events...)
}

func insertTestChoiceExposure(t *testing.T, deps *testDeps, projectID, insertID, userID string, exposedAt time.Time) {
	t.Helper()
	err := deps.CH.Exec(t.Context(), `
		INSERT INTO choice_exposures (
			project_id, insert_id, environment_key, choice_key, choice_version,
			variant_key, randomization_unit, subject_key_hash, subject_key_present,
			user_id, assignment_id, allocation_key, reason, payload_hash, exposed_at
		) VALUES (
			{projectID:UUID}, {insertID:String}, 'production', 'test_choice', 'v1',
			'control', 'user_id', 'subject-hash', 1,
			{userID:String}, 'assignment', 'allocation', 'test', 'payload', {exposedAt:DateTime64(3)}
		)
	`,
		driver.NamedValue{Name: "projectID", Value: projectID},
		driver.NamedValue{Name: "insertID", Value: insertID},
		driver.NamedValue{Name: "userID", Value: userID},
		driver.NamedValue{Name: "exposedAt", Value: exposedAt.UTC().Format("2006-01-02 15:04:05.000")},
	)
	require.NoError(t, err)
}

// requireStored checks how many rows a project has in ClickHouse tables. Inserts
// and deletes are visible as soon as they return.
func requireStored(t *testing.T, deps *testDeps, projectID string, want uint64, tables ...string) {
	t.Helper()
	for _, table := range tables {
		var count uint64
		err := deps.CH.QueryRow(t.Context(),
			"SELECT count() FROM "+table+" FINAL WHERE project_id = {projectID:UUID}",
			driver.NamedValue{Name: "projectID", Value: projectID},
		).Scan(&count)
		require.NoError(t, err)
		require.Equal(t, want, count, "%s rows of project %s", table, projectID)
	}
}

// requireUserStored checks how many rows one user has in ClickHouse tables.
func requireUserStored(t *testing.T, deps *testDeps, projectID, userID string, want uint64, tables ...string) {
	t.Helper()
	for _, table := range tables {
		var count uint64
		err := deps.CH.QueryRow(t.Context(),
			"SELECT count() FROM "+table+" FINAL WHERE project_id = {projectID:UUID} AND user_id = {userID:String}",
			driver.NamedValue{Name: "projectID", Value: projectID},
			driver.NamedValue{Name: "userID", Value: userID},
		).Scan(&count)
		require.NoError(t, err)
		require.Equal(t, want, count, "%s rows of user %s", table, userID)
	}
}

var errNoCookie = errors.New("no session cookie")

func sessionCookie(rec *httptest.ResponseRecorder) (*http.Cookie, error) {
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == auth.CookieName {
			return cookie, nil
		}
	}
	return nil, errNoCookie
}
