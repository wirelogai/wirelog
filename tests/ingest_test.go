package tests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pageViewBody = `{"event_type":"page_view"}`

func requireAccepted(t *testing.T, rec *httptest.ResponseRecorder, want float64) {
	t.Helper()
	assert.InDelta(t, want, decodeBody[map[string]any](t, rec, http.StatusOK)["accepted"], 0)
}

func TestTrackEndpoint_Events(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	requireAccepted(t, track(t, deps, project.PublicKey, `{"event_type":"page_view","user_id":"u1","event_properties":{"page":"/home"}}`), 1)
	requireAccepted(t, track(t, deps, project.PublicKey, `{"events":[{"event_type":"click"},{"event_type":"scroll"},{"event_type":"exit"}]}`), 3)
	requireAccepted(t, track(t, deps, project.PublicKey, `{"events":[{"user_id":"u1"}]}`), 0)
	requireStatus(t, track(t, deps, project.PublicKey, `{}`), http.StatusBadRequest)
}

func TestTrackEndpoint_BatchCountsEveryEventAgainstRateLimit(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	setPolicy(t, deps, project.ID, `{"events_per_minute": 5}`)
	body := `{"events":[{"event_type":"one"},{"event_type":"two"},{"event_type":"three"}]}`

	requireStatus(t, track(t, deps, project.PublicKey, body), http.StatusOK)
	requireStatus(t, track(t, deps, project.PublicKey, body), http.StatusTooManyRequests)
}

// TestKeyScopes checks every credential against every endpoint that takes one.
func TestKeyScopes(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	dashboard := string(mustJSON(t, map[string]string{"source_yaml": testDashboardYAML}))
	storeUser(t, deps, project.ID, "u3")

	endpoints := []struct{ scope, method, path, body string }{
		{"track", http.MethodPost, "/track", pageViewBody},
		{"track", http.MethodPost, "/identify", `{"user_id":"u1","device_id":"d1"}`},
		{"query", http.MethodPost, "/query", `{"q":"* | last 1h | count","format":"json"}`},
		{"dashboards", http.MethodPut, "/api/dashboard-sync/focus", dashboard},
		{"admin", http.MethodGet, "/api/gdpr/users/u3/export", ""},
		{"admin", http.MethodDelete, "/api/gdpr/users/u2", ""},
		{"instance", http.MethodGet, "/api/admin/projects", ""},
		{"instance", http.MethodGet, "/api/admin/projects/" + project.ID, ""},
		{"instance", http.MethodGet, "/api/admin/projects/" + project.ID + "/usage", ""},
	}
	credentials := []struct {
		name, key string
		scopes    string
		wrong     int // status when the scope is missing
	}{
		{"public key", project.PublicKey, "track", http.StatusForbidden},
		{"secret key", project.SecretKey, "track query dashboards admin", http.StatusForbidden},
		{"track token", createTestToken(t, deps, project, "track"), "track", http.StatusForbidden},
		{"query token", createTestToken(t, deps, project, "query"), "query", http.StatusForbidden},
		{"dashboards token", createTestToken(t, deps, project, "dashboards"), "dashboards", http.StatusForbidden},
		{"admin token", createTestToken(t, deps, project, "admin"), "admin", http.StatusForbidden},
		{"two scopes", createTestToken(t, deps, project, "query", "dashboards"), "query dashboards", http.StatusForbidden},
		{"admin key", createAdminKey(t, deps), "instance", http.StatusUnauthorized},
		{"unknown public key", "pk_invalidkey12345678901234", "", http.StatusUnauthorized},
		{"unknown secret key", "sk_invalidkey12345678901234", "", http.StatusUnauthorized},
		{"unknown token", "aat_invalidkey12345678901234", "", http.StatusUnauthorized},
		{"unknown admin key", "ak_invalidkey12345678901234", "", http.StatusUnauthorized},
		{"no key", "", "", http.StatusUnauthorized},
	}
	for _, c := range credentials {
		t.Run(c.name, func(t *testing.T) {
			for _, e := range endpoints {
				want := c.wrong
				switch {
				case strings.Contains(c.scopes, e.scope):
					want = http.StatusOK
				case e.scope == "instance": // only the instance key is even considered here
					want = http.StatusUnauthorized
				}
				rec := send(t, deps, e.method, e.path, e.body, withKey(c.key))
				assert.Equal(t, want, rec.Code, "%s %s: %s", e.method, e.path, rec.Body.String())
			}
		})
	}
}

// Only public keys may appear in URLs, which end up in logs.
func TestKeyInQueryParameter(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	queryBody := `{"q":"page_view | count"}`

	for _, c := range []struct {
		path, key, body string
		want            int
	}{
		{"/track", project.PublicKey, pageViewBody, http.StatusOK},
		{"/track", project.SecretKey, pageViewBody, http.StatusUnauthorized},
		{"/track", createTestToken(t, deps, project, "track"), pageViewBody, http.StatusUnauthorized},
		{"/query", project.PublicKey, queryBody, http.StatusForbidden},
		{"/query", project.SecretKey, queryBody, http.StatusUnauthorized},
		{"/api/admin/projects", createAdminKey(t, deps), `{"name":"x"}`, http.StatusUnauthorized},
	} {
		rec := send(t, deps, http.MethodPost, c.path+"?key="+c.key, c.body)
		assert.Equal(t, c.want, rec.Code, "%s with %.4s", c.path, c.key)
	}
}

func TestIdentifyEndpoint_StitchesAnonymousEventsAndSupportsUsersSource(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	requireStatus(t, track(t, deps, project.PublicKey, `{"event_type":"page_view","device_id":"dev-ident-1","event_properties":{"page":"/anon"}}`), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	requireStatus(t, send(t, deps, http.MethodPost, "/identify", `{
		"user_id":"alice@example.com",
		"device_id":"dev-ident-1",
		"user_properties":{"email":"alice@example.com","plan":"pro"},
		"user_property_ops":{"$add":{"login_count":1}}
	}`, withKey(project.PublicKey)), http.StatusOK)

	timeline := execQuery(t, deps, project.SecretKey, `user "alice@example.com" | last 1h`)
	assert.Equal(t, "user", timeline.Mode)
	require.NotEmpty(t, timeline.Rows)
	assert.Equal(t, "page_view", timeline.Rows[0]["event_type"])

	segmented := execQuery(t, deps, project.SecretKey, `* | where user.email_domain = "example.com" | last 1h | count`)
	assert.InDelta(t, 1, countFromResult(t, &segmented), 0)

	users := execQuery(t, deps, project.SecretKey, `users | where email_domain = "example.com" | list`)
	assert.Equal(t, "users", users.Mode)
	require.NotEmpty(t, users.Rows)
	assert.Equal(t, "alice@example.com", users.Rows[0]["user_id"])
}

func TestIdentifyEndpoint_ProfileOps(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	for _, body := range []string{
		`{"user_id":"ops@example.com","device_id":"dev-ops-1","user_properties":{"email":"ops@example.com","plan":"free","legacy":"true"}}`,
		`{"user_id":"ops@example.com","device_id":"dev-ops-1","user_property_ops":{
			"$set":{"plan":"pro"},
			"$set_once":{"signup_source":"ads","plan":"starter"},
			"$add":{"login_count":2},
			"$unset":["legacy"]
		}}`,
	} {
		requireStatus(t, send(t, deps, http.MethodPost, "/identify", body, withKey(project.PublicKey)), http.StatusOK)
	}

	var props map[string]string
	var propsNum map[string]float64
	var emailDomain string
	err := deps.CH.QueryRow(t.Context(), `
		SELECT user_properties, user_properties_num, email_domain
		FROM user_profiles FINAL
		WHERE project_id = {projectID:UUID} AND user_id = 'ops@example.com'
	`, chdriver.NamedValue{Name: "projectID", Value: project.ID}).Scan(&props, &propsNum, &emailDomain)
	require.NoError(t, err)

	assert.Equal(t, "pro", props["plan"])
	assert.Equal(t, "ads", props["signup_source"])
	assert.Equal(t, "2", props["login_count"])
	assert.InDelta(t, 2, propsNum["login_count"], 0)
	assert.NotContains(t, props, "legacy", "legacy should be removed by $unset")
	assert.Equal(t, "example.com", emailDomain)
}

// Regression: upsertProfile used ch.Exec with named params for Map/Array/DateTime64
// types, which are not supported as server-side query parameters in ClickHouse 26+.
// Switched to PrepareBatch/Append. This test ensures all typed columns round-trip.
func TestIdentifyEndpoint_AllPropertyTypesRoundTrip(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	requireStatus(t, send(t, deps, http.MethodPost, "/identify", `{
		"user_id":"typed@example.com",
		"device_id":"dev-typed-1",
		"user_properties":{"email":"typed@example.com","plan":"enterprise","score":42,"active":true,"removed":null}
	}`, withKey(project.PublicKey)), http.StatusOK)

	var props map[string]string
	var propsNum map[string]float64
	var propsBool map[string]uint8
	var nullKeys []string
	var emailDomain string
	var firstSeen, lastSeen time.Time
	projectID := chdriver.NamedValue{Name: "projectID", Value: project.ID}
	err := deps.CH.QueryRow(t.Context(), `
		SELECT user_properties, user_properties_num, user_properties_bool,
		       user_properties_null, email_domain, first_seen, last_seen
		FROM user_profiles FINAL
		WHERE project_id = {projectID:UUID} AND user_id = 'typed@example.com'
	`, projectID).Scan(&props, &propsNum, &propsBool, &nullKeys, &emailDomain, &firstSeen, &lastSeen)
	require.NoError(t, err)

	assert.Equal(t, "enterprise", props["plan"])
	assert.Equal(t, "42", props["score"])
	assert.InDelta(t, 42, propsNum["score"], 0)
	assert.Equal(t, uint8(1), propsBool["active"])
	assert.Contains(t, nullKeys, "removed")
	assert.Equal(t, "example.com", emailDomain)
	assert.False(t, firstSeen.IsZero(), "first_seen must be set")
	assert.False(t, lastSeen.IsZero(), "last_seen must be set")

	// The device mapping is also written via batch insert.
	var mappedUser string
	err = deps.CH.QueryRow(t.Context(), `
		SELECT user_id FROM device_user_map WHERE project_id = {projectID:UUID} AND device_id = 'dev-typed-1'
	`, projectID).Scan(&mappedUser)
	require.NoError(t, err)
	assert.Equal(t, "typed@example.com", mappedUser)
}

func TestTrackAndQuery_E2E(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	for i := range 5 {
		body := fmt.Sprintf(`{"event_type":"purchase","user_id":"buyer-%d","event_properties":{"amount":"%d"}}`, i, (i+1)*10)
		requireStatus(t, track(t, deps, project.PublicKey, body), http.StatusOK)
	}
	require.Equal(t, 5, deps.Buffer.Len(), "buffer should have 5 events")
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	assert.Equal(t, 0, deps.Buffer.Len(), "buffer should be empty after flush")

	result := execQuery(t, deps, project.SecretKey, `purchase | last 1h | list`)
	assert.Equal(t, "list", result.Mode)
	assert.NotEmpty(t, result.Columns)
	assert.Len(t, result.Rows, 5)
}

// metric runs a query with a single value and returns it.
func metric(t *testing.T, deps *testDeps, project *testProject, q, column string) float64 {
	t.Helper()
	result := execQuery(t, deps, project.SecretKey, q)
	require.Len(t, result.Rows, 1, q)
	value, ok := result.Rows[0][column].(float64)
	require.True(t, ok, "%s: no %q in %v", q, column, result.Rows[0])
	return value
}

func TestTrackAndQuery_MixedTypeEdgeCases_EndToEnd(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	payloads := []string{
		`{"event_type":"purchase","user_id":"buyer-1","event_properties":{"amount":100,"coupon":""},"user_properties":{"age":30}}`,
		`{"event_type":"purchase","user_id":"buyer-2","event_properties":{"amount":"20","coupon":null},"user_properties":{"age":"40"}}`,
		`{"event_type":"purchase","user_id":"buyer-3","event_properties":{"amount":"oops"},"user_properties":{"age":"unknown"}}`,
		`{"event_type":"purchase","user_id":"buyer-4","event_properties":{"amount":null},"user_properties":{"age":null}}`,
		`{"event_type":"purchase","user_id":"buyer-5","event_properties":{"amount":true},"user_properties":{"age":false}}`,
		`{"event_type":"purchase","user_id":"buyer-6","event_properties":{"amount":-5.5},"user_properties":{"age":25}}`,
		`{"event_type":"purchase","user_id":"buyer-7","event_properties":{"amount":0},"user_properties":{"age":{"raw":1}}}`,
		`{"event_type":"purchase","user_id":"buyer-8","event_properties":{"amount":{"nested":1}},"user_properties":{"age":[1,2]}}`,
	}
	for _, body := range payloads {
		requireAccepted(t, track(t, deps, project.PublicKey, body), 1)
	}
	require.NoError(t, deps.Buffer.Flush(t.Context()))

	for _, c := range []struct {
		q, column string
		want      float64
	}{
		{`purchase | last 1h | sum event_properties.amount`, "total", 114.5},
		{`purchase | last 1h | avg event_properties.amount`, "average", 28.625},
		{`purchase | last 1h | min event_properties.amount`, "min_value", -5.5},
		{`purchase | last 1h | max event_properties.amount`, "max_value", 100},
		{`purchase | last 1h | sum user_properties.age`, "total", 95},
		{`purchase | where event_properties.amount > 10 | last 1h | count`, "count", 2},
		{`purchase | where event_properties.amount >= 0 | last 1h | count`, "count", 3},
		{`purchase | where user_properties.age > 35 | last 1h | count`, "count", 1},
		{`purchase | where event_properties.amount exists | last 1h | count`, "count", 8},
		{`purchase | where event_properties.coupon exists | last 1h | count`, "count", 2},
		{`purchase | where event_properties.coupon not exists | last 1h | count`, "count", 6},
		{`purchase | last 1h | sum event_properties.non_numeric_only`, "total", 0},
		{`formula sum(purchase, event_properties.amount) / count(purchase) | last 1h`, "value", 14.3125},
		{`purchase | where event_properties.amount = "100" | last 1h | count`, "count", 1},
	} {
		assert.InDelta(t, c.want, metric(t, deps, project, c.q, c.column), 0.001, c.q)
	}

	list := execQuery(t, deps, project.SecretKey, `purchase | where user_id = "buyer-8" | last 1h | list`)
	require.Len(t, list.Rows, 1)
	props, ok := list.Rows[0]["event_properties"].(map[string]any)
	require.True(t, ok)
	assert.JSONEq(t, `{"nested":1}`, fmt.Sprint(props["amount"]))
}

func TestCrossProjectIsolation(t *testing.T) {
	deps := setupDeps(t)
	a := createTestProject(t, deps, "Project Alpha")
	b := createTestProject(t, deps, "Project Beta")

	trackN := func(p *testProject, eventType string, n int) {
		for i := range n {
			body := fmt.Sprintf(`{"event_type":%q,"user_id":"%s_user_%d"}`, eventType, eventType, i)
			requireStatus(t, track(t, deps, p.PublicKey, body), http.StatusOK)
		}
	}
	trackN(a, "alpha_event", 5)
	trackN(b, "beta_event", 3)
	trackN(a, "shared_type", 2)
	trackN(b, "shared_type", 1)
	require.NoError(t, deps.Buffer.Flush(t.Context()))

	for _, c := range []struct {
		source   string
		inA, inB float64
	}{
		{"alpha_event", 5, 0},
		{"beta_event", 0, 3},
		{"shared_type", 2, 1},
		{"*", 7, 4},
	} {
		for project, want := range map[*testProject]float64{a: c.inA, b: c.inB} {
			for name, key := range map[string]string{
				"secret key": project.SecretKey,
				"token":      createTestToken(t, deps, project, "query"),
			} {
				result := execQuery(t, deps, key, c.source+" | last 1h | count")
				assert.InDelta(t, want, countFromResult(t, &result), 0, "%s in %s with %s", c.source, project.Name, name)
			}
		}
	}

	// One project's credentials cannot export or erase another project's user.
	requireStatus(t, send(t, deps, http.MethodDelete, "/api/gdpr/users/alpha_event_user_0", "", withKey(b.SecretKey)), http.StatusOK)
	requireUserStored(t, deps, a.ID, "alpha_event_user_0", 1, "events")
	export := send(t, deps, http.MethodGet, "/api/gdpr/users/alpha_event_user_0/export", "", withKey(b.SecretKey))
	requireStatus(t, export, http.StatusNotFound)
}

func TestQueryEndpoint_Formats(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	insertTestEvents(t, deps, project.ID, 3, "format_test")

	jsonRec := query(t, deps, project.SecretKey, "format_test | last 1h | count", "json")
	requireStatus(t, jsonRec, http.StatusOK)
	assert.Contains(t, jsonRec.Header().Get("Content-Type"), "application/json")

	markdown := query(t, deps, project.SecretKey, "format_test | last 1h | count", "")
	requireStatus(t, markdown, http.StatusOK)
	assert.Contains(t, markdown.Header().Get("Content-Type"), "text/markdown")

	csv := query(t, deps, project.SecretKey, "format_test | last 1h | list", "csv")
	requireStatus(t, csv, http.StatusOK)
	assert.Contains(t, csv.Header().Get("Content-Type"), "text/csv")
	assert.Contains(t, csv.Header().Get("Content-Disposition"), "attachment")
	lines := strings.Split(strings.TrimRight(csv.Body.String(), "\n"), "\n")
	assert.Len(t, lines, 4, "expected header + 3 data rows")
	assert.Contains(t, lines[0], "event_type")
	assert.Contains(t, lines[0], "user_id")

	count := query(t, deps, project.SecretKey, "format_test | last 1h | count", "csv")
	requireStatus(t, count, http.StatusOK)
	assert.Contains(t, count.Body.String(), "count")

	empty := query(t, deps, project.SecretKey, "nonexistent_csv | last 1h | count", "csv")
	requireStatus(t, empty, http.StatusOK)
	assert.Contains(t, empty.Header().Get("Content-Type"), "text/csv")
}

func TestQueryEndpoint_Errors(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	invalid := query(t, deps, project.SecretKey, "invalid query syntax ???", "json")
	assert.Equal(t, "application/json", invalid.Header().Get("Content-Type"))
	assert.Contains(t, decodeBody[map[string]string](t, invalid, http.StatusBadRequest)["error"], "parse error")

	// User input in an error is still valid JSON.
	quoted := query(t, deps, project.SecretKey, `signup | where "quoted".`, "json")
	assert.Contains(t, decodeBody[map[string]string](t, quoted, http.StatusBadRequest)["error"], `"quoted"`)

	// Legacy source-as-filter syntax is no longer supported.
	requireStatus(t, query(t, deps, project.SecretKey, `event_type = "legacy_test" | last 1h | count`, "json"), http.StatusBadRequest)
	requireStatus(t, query(t, deps, project.SecretKey, "", "json"), http.StatusBadRequest)
	requireStatus(t, query(t, deps, project.SecretKey, strings.Repeat("a", 1_100_000), "json"), http.StatusRequestEntityTooLarge)
}

// Changes that follow a large batch at once must win over it.
func TestTrack_IdentityTimesAreNeverInTheFuture(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	event := func(email string) string {
		return `{"event_type":"seen","user_id":"` + email + `","device_id":"d","user_properties":{"email":"` + email + `"}}`
	}
	one := strings.ReplaceAll(event("old@example.com"), `"user_id":"old@example.com"`, `"user_id":"u"`)
	batch := `{"events":[` + strings.Repeat(one+",", 998) + one + `]}`
	requireAccepted(t, track(t, deps, project.PublicKey, batch), 999)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	requireAccepted(t, track(t, deps, project.PublicKey, strings.ReplaceAll(one, "old@", "new@")), 1)
	requireAccepted(t, track(t, deps, project.PublicKey, `{"event_type":"seen","user_id":"u2","device_id":"d"}`), 1)
	require.NoError(t, deps.Buffer.Flush(t.Context()))

	var email, mapped string
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT email FROM user_profiles FINAL WHERE project_id = ? AND user_id = 'u'", project.ID).Scan(&email))
	assert.Equal(t, "new@example.com", email)
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT user_id FROM device_user_map FINAL WHERE project_id = ? AND device_id = 'd'", project.ID).Scan(&mapped))
	assert.Equal(t, "u2", mapped)
}

func TestTrack_RefusesEventsAfterShutdown(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	require.NoError(t, deps.Buffer.Shutdown(t.Context()))
	rec := track(t, deps, project.PublicKey, pageViewBody)
	requireStatus(t, rec, http.StatusServiceUnavailable)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
}
