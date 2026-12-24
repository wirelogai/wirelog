package tests

import (
	"context"
	"fmt"
	"testing"
	"time"

	"wirelog/internal/db"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Coverage-gap helpers: device_user_map and user_profiles insertion
// ---------------------------------------------------------------------------

type deviceUserMapping struct {
	DeviceID string
	UserID   string
}

type userProfileSpec struct { //nolint:govet // fieldalignment: positional literals depend on field order
	UserID         string
	Email          string
	EmailDomain    string
	UserProperties map[string]string
}

func insertDeviceUserMaps(t *testing.T, deps *testDeps, projectID string, mappings []deviceUserMapping) {
	t.Helper()
	ctx := context.Background()
	batch, batchErr := deps.CH.PrepareBatch(ctx,
		`INSERT INTO device_user_map (project_id, device_id, user_id, updated_at)`)
	require.NoError(t, batchErr)
	defer batch.Close()
	now := time.Now().UTC()
	for _, m := range mappings {
		appendErr := batch.Append(projectID, m.DeviceID, m.UserID, now)
		require.NoError(t, appendErr)
	}
	require.NoError(t, batch.Send())
	time.Sleep(300 * time.Millisecond)
}

func insertUserProfiles(t *testing.T, deps *testDeps, projectID string, profiles []userProfileSpec) {
	t.Helper()
	ctx := context.Background()
	batch, batchErr := deps.CH.PrepareBatch(ctx, `INSERT INTO user_profiles (
		project_id, user_id, email, email_domain,
		user_properties, user_properties_num, user_properties_bool, user_properties_null,
		first_seen, last_seen, updated_at
	)`)
	require.NoError(t, batchErr)
	defer batch.Close()
	now := time.Now().UTC()
	for _, p := range profiles {
		props := p.UserProperties
		if props == nil {
			props = map[string]string{}
		}
		appendErr := batch.Append(
			projectID, p.UserID, p.Email, p.EmailDomain,
			props,
			map[string]float64{},
			map[string]uint8{},
			[]string{},
			now, now, now,
		)
		require.NoError(t, appendErr)
	}
	require.NoError(t, batch.Send())
	time.Sleep(500 * time.Millisecond)
}

// ---------------------------------------------------------------------------
// Coverage dataset
//
// 10 events, 3 identified users + 1 anonymous device mapped via
// device_user_map, and 4 user profiles in user_profiles.
//
// Exercises: distinct_id stitching, user.X profile fields, regex operators,
// numeric comparisons, OR logic, and users directory queries.
//
// Event index | type       | user        | amount | page       | browser | country
// ----------- | ---------- | ----------- | ------ | ---------- | ------- | -------
// 0           | page_view  | user-alpha  | 100    | /home      | Chrome  | US
// 1           | page_view  | user-alpha  | 200    | /pricing   | Chrome  | US
// 2           | signup     | user-alpha  | 0      | /signup    | Chrome  | US
// 3           | purchase   | user-alpha  | 500    | /checkout  | Chrome  | US
// 4           | page_view  | user-beta   | 50     | /home      | Firefox | DE
// 5           | page_view  | user-beta   | 75     | /docs      | Firefox | DE
// 6           | signup     | user-beta   | 0      | /signup    | Firefox | DE
// 7           | page_view  | user-gamma  | 30     | /home      | Safari  | JP
// 8           | click      | user-gamma  | 10     | /features  | Safari  | JP
// 9           | page_view  | (anonymous) | 25     | /home      | Chrome  | US
//
// Identity: dev-anon → user-delta via device_user_map
// Profiles: user-alpha (example.com, pro), user-beta (example.com, free),
//           user-gamma (example.org, free), user-delta (example.org, pro)
// ---------------------------------------------------------------------------

func buildCoverageDataset(baseTime time.Time) []eventSpec {
	return []eventSpec{
		// user-alpha: Chrome/macOS/web (4 events)
		{
			EventType: "page_view", UserID: "user-alpha", DeviceID: "dev-alpha", SessionID: "sess-a1",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.1",
			EventProps: map[string]string{"page": "/home", "amount": "100", "country": "US"},
			UserProps:  map[string]string{"company": "acme"},
			Time:       baseTime.Add(-10 * time.Minute),
		},
		{
			EventType: "page_view", UserID: "user-alpha", DeviceID: "dev-alpha", SessionID: "sess-a1",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.1",
			EventProps: map[string]string{"page": "/pricing", "amount": "200", "country": "US"},
			UserProps:  map[string]string{"company": "acme"},
			Time:       baseTime.Add(-9 * time.Minute),
		},
		{
			EventType: "signup", UserID: "user-alpha", DeviceID: "dev-alpha", SessionID: "sess-a1",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.1",
			EventProps: map[string]string{"page": "/signup", "amount": "0", "country": "US"},
			UserProps:  map[string]string{"company": "acme"},
			Time:       baseTime.Add(-8 * time.Minute),
		},
		{
			EventType: "purchase", UserID: "user-alpha", DeviceID: "dev-alpha", SessionID: "sess-a2",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.1",
			EventProps: map[string]string{"page": "/checkout", "amount": "500", "country": "US"},
			UserProps:  map[string]string{"company": "acme"},
			Time:       baseTime.Add(-7 * time.Minute),
		},
		// user-beta: Firefox/Windows/web (3 events)
		{
			EventType: "page_view", UserID: "user-beta", DeviceID: "dev-beta", SessionID: "sess-b1",
			Browser: "Firefox", BrowserVer: "115", OS: "Windows", OSVer: "11", DeviceType: "desktop",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.2",
			EventProps: map[string]string{"page": "/home", "amount": "50", "country": "DE"},
			UserProps:  map[string]string{"company": "acme"},
			Time:       baseTime.Add(-6 * time.Minute),
		},
		{
			EventType: "page_view", UserID: "user-beta", DeviceID: "dev-beta", SessionID: "sess-b1",
			Browser: "Firefox", BrowserVer: "115", OS: "Windows", OSVer: "11", DeviceType: "desktop",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.2",
			EventProps: map[string]string{"page": "/docs", "amount": "75", "country": "DE"},
			UserProps:  map[string]string{"company": "acme"},
			Time:       baseTime.Add(-5 * time.Minute),
		},
		{
			EventType: "signup", UserID: "user-beta", DeviceID: "dev-beta", SessionID: "sess-b1",
			Browser: "Firefox", BrowserVer: "115", OS: "Windows", OSVer: "11", DeviceType: "desktop",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.2",
			EventProps: map[string]string{"page": "/signup", "amount": "0", "country": "DE"},
			UserProps:  map[string]string{"company": "acme"},
			Time:       baseTime.Add(-4 * time.Minute),
		},
		// user-gamma: Safari/iOS/ios (2 events)
		{
			EventType: "page_view", UserID: "user-gamma", DeviceID: "dev-gamma", SessionID: "sess-g1",
			Browser: "Safari", BrowserVer: "17", OS: "iOS", OSVer: "17", DeviceType: "mobile",
			Platform: "ios", Library: "swift-sdk", IP: "10.0.0.3",
			EventProps: map[string]string{"page": "/home", "amount": "30", "country": "JP"},
			UserProps:  map[string]string{"company": "other"},
			Time:       baseTime.Add(-3 * time.Minute),
		},
		{
			EventType: "click", UserID: "user-gamma", DeviceID: "dev-gamma", SessionID: "sess-g1",
			Browser: "Safari", BrowserVer: "17", OS: "iOS", OSVer: "17", DeviceType: "mobile",
			Platform: "ios", Library: "swift-sdk", IP: "10.0.0.3",
			EventProps: map[string]string{"page": "/features", "amount": "10", "country": "JP"},
			UserProps:  map[string]string{"company": "other"},
			Time:       baseTime.Add(-2 * time.Minute),
		},
		// Anonymous device (→ user-delta via device_user_map): Chrome/Android/web (1 event)
		{
			EventType: "page_view", UserID: "", DeviceID: "dev-anon", SessionID: "sess-d1",
			Browser: "Chrome", BrowserVer: "120", OS: "Android", OSVer: "14", DeviceType: "mobile",
			Platform: "web", Library: "js-sdk", IP: "10.0.0.4",
			EventProps: map[string]string{"page": "/home", "amount": "25", "country": "US"},
			UserProps:  map[string]string{},
			Time:       baseTime.Add(-1 * time.Minute),
		},
	}
}

// ---------------------------------------------------------------------------
// TestQueryCoverage exercises documented query patterns that are NOT covered
// by query_language_test.go or query_advanced_test.go:
//
//   - distinct_id identity stitching (device_user_map JOIN)
//   - user.X profile field filtering (user_profiles JOIN)
//   - Pre-identify attribution (anonymous events attributed after mapping)
//   - Regex operators (~ and !~)
//   - Numeric comparison operators (>, <, >=, <=)
//   - OR logical operator in where clauses
//   - Users directory queries (users | list, users | count)
// ---------------------------------------------------------------------------

func TestQueryCoverage(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	// Set high query rate limits for this project
	setPolicy(t, deps, project.ID, `{"queries_per_minute": 10000, "queries_per_hour": 100000}`)

	baseTime := time.Now().UTC()
	insertEvents(t, deps, project.ID, buildCoverageDataset(baseTime))
	insertDeviceUserMaps(t, deps, project.ID, []deviceUserMapping{
		{DeviceID: "dev-anon", UserID: "user-delta"},
	})
	insertUserProfiles(t, deps, project.ID, []userProfileSpec{
		{UserID: "user-alpha", Email: "alice@example.com", EmailDomain: "example.com", UserProperties: map[string]string{"plan": "pro"}},
		{UserID: "user-beta", Email: "bob@example.com", EmailDomain: "example.com", UserProperties: map[string]string{"plan": "free"}},
		{UserID: "user-gamma", Email: "carol@example.org", EmailDomain: "example.org", UserProperties: map[string]string{"plan": "free"}},
		{UserID: "user-delta", Email: "dave@example.org", EmailDomain: "example.org", UserProperties: map[string]string{"plan": "pro"}},
	})
	sk := project.SecretKey

	// -------------------------------------------------------------------
	// 1. Identity: distinct_id stitching via device_user_map
	// -------------------------------------------------------------------

	t.Run("UniqueDistinctID", func(t *testing.T) {
		// 4 unique: user-alpha, user-beta, user-gamma, user-delta (via dev-anon mapping)
		r := execQuery(t, router, sk, `* | last 1h | unique distinct_id`)
		assert.InDelta(t, float64(4), uniqueFromResult(t, &r), 0)
	})

	t.Run("UniqueDistinctID_ByBrowser", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 1h | unique distinct_id by _browser`)
		assert.Equal(t, "aggregate", r.Mode)
		rowMap := map[string]float64{}
		for _, row := range r.Rows {
			b := fmt.Sprintf("%v", row["_browser"])
			rowMap[b] = toFloat(row["unique_count"])
		}
		// Chrome: user-alpha + user-delta (via dev-anon) = 2
		// Firefox: user-beta = 1
		// Safari: user-gamma = 1
		assert.InDelta(t, float64(2), rowMap["Chrome"], 0, "Chrome distinct users")
		assert.InDelta(t, float64(1), rowMap["Firefox"], 0, "Firefox distinct users")
		assert.InDelta(t, float64(1), rowMap["Safari"], 0, "Safari distinct users")
	})

	t.Run("PreIdentifyAttribution", func(t *testing.T) {
		// user "user-delta" should find the anonymous event via device_user_map
		r := execQuery(t, router, sk, `user "user-delta" | last 1h`)
		assert.Equal(t, "user", r.Mode)
		require.Len(t, r.Rows, 1, "anonymous event should be attributed to user-delta")
		assert.Equal(t, "page_view", fmt.Sprintf("%v", r.Rows[0]["event_type"]))
	})

	// -------------------------------------------------------------------
	// 2. User profile fields (user.X) — triggers user_profiles JOIN
	// -------------------------------------------------------------------

	t.Run("UserProfile_EmailDomain", func(t *testing.T) {
		// example.com: user-alpha (4 events) + user-beta (3 events) = 7
		r := execQuery(t, router, sk, `* | where user.email_domain = "example.com" | last 1h | count`)
		assert.InDelta(t, float64(7), countFromResult(t, &r), 0)
	})

	t.Run("UserProfile_Plan", func(t *testing.T) {
		// pro: user-alpha (4) + user-delta via dev-anon (1) = 5
		r := execQuery(t, router, sk, `* | where user.plan = "pro" | last 1h | count`)
		assert.InDelta(t, float64(5), countFromResult(t, &r), 0)
	})

	t.Run("UserProfile_CountByEventType", func(t *testing.T) {
		// example.com events broken down by type
		r := execQuery(t, router, sk, `* | where user.email_domain = "example.com" | last 1h | count by event_type`)
		assert.Equal(t, "aggregate", r.Mode)
		rowMap := map[string]float64{}
		for _, row := range r.Rows {
			et := fmt.Sprintf("%v", row["event_type"])
			rowMap[et] = toFloat(row["count"])
		}
		assert.InDelta(t, float64(4), rowMap["page_view"], 0)
		assert.InDelta(t, float64(2), rowMap["signup"], 0)
		assert.InDelta(t, float64(1), rowMap["purchase"], 0)
	})

	t.Run("UserProfile_Partition", func(t *testing.T) {
		// example.com + example.org should equal total
		rAcme := execQuery(t, router, sk, `* | where user.email_domain = "example.com" | last 1h | count`)
		rOther := execQuery(t, router, sk, `* | where user.email_domain = "example.org" | last 1h | count`)
		sum := countFromResult(t, &rAcme) + countFromResult(t, &rOther)
		assert.InDelta(t, float64(10), sum, 0,
			"example.com + example.org events should equal total")
	})

	// -------------------------------------------------------------------
	// 3. Regex operators (~ and !~)
	// -------------------------------------------------------------------

	t.Run("Regex_Match", func(t *testing.T) {
		// Pages starting with /h or /p: /home(4) + /pricing(1) = 5
		r := execQuery(t, router, sk, `* | where event_properties.page ~ "^/[hp]" | last 1h | count`)
		assert.InDelta(t, float64(5), countFromResult(t, &r), 0)
	})

	t.Run("Regex_NotMatch", func(t *testing.T) {
		// NOT starting with /h or /p: /signup(2) + /checkout(1) + /docs(1) + /features(1) = 5
		r := execQuery(t, router, sk, `* | where event_properties.page !~ "^/[hp]" | last 1h | count`)
		assert.InDelta(t, float64(5), countFromResult(t, &r), 0)
	})

	t.Run("Regex_Partition", func(t *testing.T) {
		rMatch := execQuery(t, router, sk, `* | where event_properties.page ~ "^/[hp]" | last 1h | count`)
		rNot := execQuery(t, router, sk, `* | where event_properties.page !~ "^/[hp]" | last 1h | count`)
		sum := countFromResult(t, &rMatch) + countFromResult(t, &rNot)
		assert.InDelta(t, float64(10), sum, 0, "~ + !~ should partition all events")
	})

	// -------------------------------------------------------------------
	// 4. Numeric comparison operators (>, <, >=, <=)
	// -------------------------------------------------------------------

	t.Run("GreaterThan", func(t *testing.T) {
		// amount > 100: 200 (idx 1), 500 (idx 3) = 2
		r := execQuery(t, router, sk, `* | where event_properties.amount > "100" | last 1h | count`)
		assert.InDelta(t, float64(2), countFromResult(t, &r), 0)
	})

	t.Run("LessThan", func(t *testing.T) {
		// amount < 50: 0 (idx 2), 0 (idx 6), 30 (idx 7), 10 (idx 8), 25 (idx 9) = 5
		r := execQuery(t, router, sk, `* | where event_properties.amount < "50" | last 1h | count`)
		assert.InDelta(t, float64(5), countFromResult(t, &r), 0)
	})

	t.Run("GreaterOrEqual", func(t *testing.T) {
		// amount >= 100: 100 (idx 0), 200 (idx 1), 500 (idx 3) = 3
		r := execQuery(t, router, sk, `* | where event_properties.amount >= "100" | last 1h | count`)
		assert.InDelta(t, float64(3), countFromResult(t, &r), 0)
	})

	t.Run("LessOrEqual", func(t *testing.T) {
		// amount <= 50: 0 (idx 2), 50 (idx 4), 0 (idx 6), 30 (idx 7), 10 (idx 8), 25 (idx 9) = 6
		r := execQuery(t, router, sk, `* | where event_properties.amount <= "50" | last 1h | count`)
		assert.InDelta(t, float64(6), countFromResult(t, &r), 0)
	})

	t.Run("NumericComparison_Partition", func(t *testing.T) {
		rGT := execQuery(t, router, sk, `* | where event_properties.amount > "100" | last 1h | count`)
		rLE := execQuery(t, router, sk, `* | where event_properties.amount <= "100" | last 1h | count`)
		sum := countFromResult(t, &rGT) + countFromResult(t, &rLE)
		assert.InDelta(t, float64(10), sum, 0, "> N + <= N should partition all events")
	})

	// -------------------------------------------------------------------
	// 5. OR logical operator
	// -------------------------------------------------------------------

	t.Run("WhereOR", func(t *testing.T) {
		// Chrome(5) or Firefox(3) = 8
		r := execQuery(t, router, sk,
			`* | where _browser = "Chrome" or _browser = "Firefox" | last 1h | count`)
		assert.InDelta(t, float64(8), countFromResult(t, &r), 0)
	})

	t.Run("OR_PlusRemainderEqualsTotal", func(t *testing.T) {
		rOr := execQuery(t, router, sk,
			`* | where _browser = "Chrome" or _browser = "Firefox" | last 1h | count`)
		rSafari := execQuery(t, router, sk,
			`* | where _browser = "Safari" | last 1h | count`)
		sum := countFromResult(t, &rOr) + countFromResult(t, &rSafari)
		assert.InDelta(t, float64(10), sum, 0, "OR result + remaining should equal total")
	})

	// -------------------------------------------------------------------
	// 6. Users directory (user_profiles table)
	// -------------------------------------------------------------------

	t.Run("Users_List", func(t *testing.T) {
		r := execQuery(t, router, sk, `users | list`)
		assert.Equal(t, "users", r.Mode)
		assert.Len(t, r.Rows, 4, "should list all 4 user profiles")
	})

	t.Run("Users_FilterByEmailDomain", func(t *testing.T) {
		r := execQuery(t, router, sk, `users | where email_domain = "example.com" | list`)
		assert.Equal(t, "users", r.Mode)
		assert.Len(t, r.Rows, 2, "should list 2 example.com users")
	})

	t.Run("Users_FilterByProfileField", func(t *testing.T) {
		// user.email_domain also resolves in users context
		r := execQuery(t, router, sk, `users | where user.email_domain = "example.org" | list`)
		assert.Equal(t, "users", r.Mode)
		assert.Len(t, r.Rows, 2, "should list 2 example.org users")
	})

	t.Run("Users_FilterByPlan", func(t *testing.T) {
		r := execQuery(t, router, sk, `users | where user.plan = "pro" | list`)
		assert.Equal(t, "users", r.Mode)
		assert.Len(t, r.Rows, 2, "should list 2 pro users (user-alpha, user-delta)")
	})

	t.Run("Users_Count", func(t *testing.T) {
		r := execQuery(t, router, sk, `users | count`)
		assert.Equal(t, "aggregate", r.Mode)
		assert.InDelta(t, float64(4), countFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 7. session.* fields across event + sessions sources
	// -------------------------------------------------------------------

	t.Run("SessionFields_EventSource", func(t *testing.T) {
		// Sessions with >=2 events: sess-a1 (3), sess-b1 (3), sess-g1 (2) => 8 events total
		r := execQuery(t, router, sk, `* | where session.event_count >= "2" | last 1h | count`)
		assert.InDelta(t, float64(8), countFromResult(t, &r), 0)
	})

	t.Run("SessionFields_SessionsSource", func(t *testing.T) {
		// Same condition at session level should return 3 sessions.
		r := execQuery(t, router, sk, `sessions | where session.event_count >= "2" | last 1h | count`)
		assert.Equal(t, "session", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
		assert.InDelta(t, float64(3), toFloat(r.Rows[0]["count"]), 0)
	})

	t.Run("UserLastSessionFields_EventSource", func(t *testing.T) {
		// Latest stitched sessions with >=2 events are user-beta (3) and user-gamma (2).
		// Matching events across those users = 5 total.
		r := execQuery(t, router, sk, `* | where user_last_session.event_count >= "2" | last 1h | count`)
		assert.InDelta(t, float64(5), countFromResult(t, &r), 0)
	})
}

// When a project has more devices than profiles and more events than devices,
// ClickHouse 26.1 reordered the joins and lost a condition. The second project
// got 420.
func TestUserFilterCountsEachEventOnce(t *testing.T) {
	deps := setupDeps(t)
	mappings := make([]deviceUserMapping, 0, 5)
	for i := range cap(mappings) {
		mappings = append(mappings, deviceUserMapping{DeviceID: fmt.Sprintf("d%d", i), UserID: fmt.Sprintf("u%d", i)})
	}
	for _, name := range []string{"First", "Second"} {
		project := createTestProject(t, deps, name)
		insertEvents(t, deps, project.ID, buildCoverageDataset(time.Now().UTC()))
		require.NoError(t, deps.CH.Exec(t.Context(), `
			INSERT INTO events (project_id, insert_id, event_type, user_id, device_id, time)
			SELECT {projectID:UUID}, toString(number), 'page_view', 'nobody', 'd', now64(3) - 60 FROM numbers(200)
		`, db.Param("projectID", project.ID)))
		insertUserProfiles(t, deps, project.ID, []userProfileSpec{
			{UserID: "user-alpha", UserProperties: map[string]string{"plan": "pro"}},
			{UserID: "user-beta", UserProperties: map[string]string{"plan": "free"}},
			{UserID: "user-gamma", UserProperties: map[string]string{"plan": "pro"}},
		})
		insertDeviceUserMaps(t, deps, project.ID, mappings)
		r := execQuery(t, deps.App, project.SecretKey, `* | where user.plan = "pro" | last 1h | count`)
		assert.InDelta(t, float64(6), countFromResult(t, &r), 0, name)
	}
}
