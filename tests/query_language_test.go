package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"wirelog/internal/service"
)

// ---------------------------------------------------------------------------
// Query‑language test helpers
//
// Every query in this file goes through these helpers so we can change the
// wire format (endpoint path, request/response shape) in one place.
// ---------------------------------------------------------------------------

// queryResult is the parsed JSON response from /query.
//
//nolint:govet // Keep test helper fields grouped like the API response.
type queryResult struct {
	Mode        string           `json:"mode"`
	Columns     []string         `json:"columns"`
	Rows        []map[string]any `json:"rows"`
	Metadata    map[string]any   `json:"metadata"`
	Total       int              `json:"total"`
	ElapsedMs   int64            `json:"elapsed_ms"`
	RowsScanned int64            `json:"rows_scanned"`
}

// execQuery sends a query through the real /query endpoint and returns the
// parsed result.  It fails the test on non‑200 responses.
func execQuery(t *testing.T, router http.Handler, secretKey, q string) queryResult {
	t.Helper()
	body, err := json.Marshal(map[string]string{"q": q, "format": "json"})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/query", bytes.NewReader(body))
	req.Header.Set("X-Api-Key", secretKey)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "query %q failed: %s", q, w.Body.String())
	var result queryResult
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result), "bad json: %s", w.Body.String())
	return result
}

// execQueryExpectError sends a query and asserts it returns HTTP 400.
func execQueryExpectError(t *testing.T, router http.Handler, secretKey, q string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"q": q, "format": "json"})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/query", bytes.NewReader(body))
	req.Header.Set("X-Api-Key", secretKey)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code, "query %q expected status 400, got %d: %s", q, w.Code, w.Body.String())
}

// countFromResult extracts the single count value from an aggregate query.
func countFromResult(t *testing.T, r *queryResult) float64 {
	t.Helper()
	require.Equal(t, "aggregate", r.Mode, "expected aggregate mode")
	require.GreaterOrEqual(t, len(r.Rows), 1, "expected at least 1 row")
	v, ok := r.Rows[0]["count"]
	require.True(t, ok, "no 'count' column in row: %v", r.Rows[0])
	return toFloat(v)
}

// uniqueFromResult extracts the single unique_count value.
func uniqueFromResult(t *testing.T, r *queryResult) float64 {
	t.Helper()
	require.Equal(t, "aggregate", r.Mode)
	require.GreaterOrEqual(t, len(r.Rows), 1)
	v, ok := r.Rows[0]["unique_count"]
	require.True(t, ok, "no 'unique_count' column: %v", r.Rows[0])
	return toFloat(v)
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case uint64:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

// ---------------------------------------------------------------------------
// Dataset builder
// ---------------------------------------------------------------------------

type eventSpec struct {
	Time       time.Time
	EventProps map[string]string
	UserProps  map[string]string
	OS         string
	Browser    string
	BrowserVer string
	EventType  string
	OSVer      string
	DeviceType string
	Platform   string
	Library    string
	IP         string
	SessionID  string
	DeviceID   string
	UserID     string
}

// insertEvents inserts a batch of fully specified events into ClickHouse.
func insertEvents(t *testing.T, deps *testDeps, projectID string, events []eventSpec) {
	t.Helper()
	ctx := context.Background()
	batch, err := deps.CH.PrepareBatch(ctx, `
		INSERT INTO events (
			project_id, insert_id, event_type, event_properties,
			user_id, device_id, session_id, user_properties,
			_ip, _ua, _browser, _browser_version, _os, _os_version,
			_device_type, _platform, _library,
			_url, _path, _path_clean, _hostname, _title, _referrer, _referrer_domain,
			time
		)
	`)
	require.NoError(t, err)
	defer batch.Close()

	for i := range events {
		e := &events[i]
		ep := e.EventProps
		if ep == nil {
			ep = map[string]string{}
		}
		up := e.UserProps
		if up == nil {
			up = map[string]string{}
		}
		// Extract promoted page fields from event properties, mirroring enrichment.
		pageURL := ep["url"]
		pagePath, pageHostname := extractTestURLComponents(pageURL)
		pagePathClean := service.NormalizePathSegments(pagePath)
		pageTitle := ep["title"]
		pageReferrer := ep["referrer"]
		pageReferrerDomain := ep["referring_domain"]

		err := batch.Append(
			projectID,
			fmt.Sprintf("ql-%s-%d", e.EventType, i),
			e.EventType,
			ep,
			e.UserID,
			e.DeviceID,
			e.SessionID,
			up,
			e.IP,
			"TestUA/1.0",
			e.Browser,
			e.BrowserVer,
			e.OS,
			e.OSVer,
			e.DeviceType,
			e.Platform,
			e.Library,
			pageURL,
			pagePath,
			pagePathClean,
			pageHostname,
			pageTitle,
			pageReferrer,
			pageReferrerDomain,
			e.Time,
		)
		require.NoError(t, err, "append event %d", i)
	}
	require.NoError(t, batch.Send())
	time.Sleep(300 * time.Millisecond)
}

// extractTestURLComponents extracts path and hostname from a URL string (test helper).
func extractTestURLComponents(rawURL string) (path, hostname string) {
	if rawURL == "" {
		return "", ""
	}
	parsed, parseErr := url.Parse(rawURL)
	if parseErr != nil {
		return "", ""
	}
	p := parsed.Path
	if p == "" {
		p = "/"
	}
	return p, parsed.Hostname()
}

// ---------------------------------------------------------------------------
// Deterministic dataset
//
// 200 events across 4 event types, 20 users, 3 browsers, 2 OSes, etc.
// Every value is deterministic so assertions can be exact.
// ---------------------------------------------------------------------------

//nolint:gochecknoglobals // test-only deterministic dataset constants
var (
	eventTypes = []string{"page_view", "click", "signup", "purchase"}
	browsers   = []string{"Chrome", "Firefox", "Safari"}
	oses       = []string{"macOS", "Windows"}
	devices    = []string{"desktop", "mobile"}
	platforms  = []string{"web", "ios"}
	libraries  = []string{"js-sdk", "swift-sdk"}
)

const (
	totalEvents   = 200
	browserChrome = "Chrome"
	osMacOS       = "macOS"
	planPro       = "pro"
)

func buildDataset(baseTime time.Time) []eventSpec {
	events := make([]eventSpec, 0, totalEvents)
	for i := range totalEvents {
		etIdx := i % len(eventTypes)
		userIdx := i % 20
		browserIdx := i % len(browsers)
		osIdx := i % len(oses)
		deviceIdx := i % len(devices)
		platformIdx := i % len(platforms)
		libIdx := i % len(libraries)

		amount := (i + 1) * 10
		plan := "free"
		if i%3 == 0 {
			plan = planPro
		}
		country := "US"
		switch i % 4 {
		case 0:
			country = "DE"
		case 1:
			country = "JP"
		}

		events = append(events, eventSpec{
			EventType:  eventTypes[etIdx],
			UserID:     fmt.Sprintf("user-%02d", userIdx),
			DeviceID:   fmt.Sprintf("dev-%02d", userIdx),
			SessionID:  fmt.Sprintf("sess-%04d", i),
			Browser:    browsers[browserIdx],
			BrowserVer: strconv.Itoa(100 + browserIdx),
			OS:         oses[osIdx],
			OSVer:      fmt.Sprintf("1%d", osIdx),
			DeviceType: devices[deviceIdx],
			Platform:   platforms[platformIdx],
			Library:    libraries[libIdx],
			IP:         fmt.Sprintf("10.0.%d.%d", i/256, i%256),
			EventProps: map[string]string{
				"page":    fmt.Sprintf("/page-%d", i%10),
				"amount":  strconv.Itoa(amount),
				"plan":    plan,
				"country": country,
			},
			UserProps: map[string]string{
				"company": fmt.Sprintf("corp-%d", userIdx%5),
				"role":    fmt.Sprintf("role-%d", userIdx%3),
			},
			// Spread events over the past hour
			Time: baseTime.Add(-time.Duration(totalEvents-i) * time.Second),
		})
	}
	return events
}

// ---------------------------------------------------------------------------
// Shared test fixture — single setup, all subtests run against it
// ---------------------------------------------------------------------------

func TestQueryLanguage(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	// Set high query rate limits for this project (test runs 80+ queries)
	setPolicy(t, deps, project.ID, `{"queries_per_minute": 10000, "queries_per_hour": 100000}`)

	baseTime := time.Now().UTC()
	dataset := buildDataset(baseTime)
	insertEvents(t, deps, project.ID, dataset)
	sk := project.SecretKey

	// Pre‑calculate expected values from the dataset
	countByType := map[string]int{}
	uniqueUsersByType := map[string]map[string]bool{}
	countByBrowser := map[string]int{}
	countByOS := map[string]int{}
	countByDeviceType := map[string]int{}
	countByPlatform := map[string]int{}
	countByCountry := map[string]int{} // event_properties.country
	countByPlan := map[string]int{}
	countByPage := map[string]int{}
	uniqueUsersGlobal := map[string]bool{}
	uniqueSessionsGlobal := map[string]bool{}

	for _, e := range dataset {
		countByType[e.EventType]++
		if uniqueUsersByType[e.EventType] == nil {
			uniqueUsersByType[e.EventType] = map[string]bool{}
		}
		uniqueUsersByType[e.EventType][e.UserID] = true
		countByBrowser[e.Browser]++
		countByOS[e.OS]++
		countByDeviceType[e.DeviceType]++
		countByPlatform[e.Platform]++
		countByCountry[e.EventProps["country"]]++
		countByPlan[e.EventProps["plan"]]++
		countByPage[e.EventProps["page"]]++
		uniqueUsersGlobal[e.UserID] = true
		uniqueSessionsGlobal[e.SessionID] = true
	}

	// -------------------------------------------------------------------
	// 1. Basic equality filter on every core field
	// -------------------------------------------------------------------

	t.Run("FilterByEventType", func(t *testing.T) {
		for _, et := range eventTypes {
			r := execQuery(t, router, sk, fmt.Sprintf(`%s | last 1h | count`, et))
			assert.InDelta(t, float64(countByType[et]), countFromResult(t, &r), 0, "event_type=%s", et)
		}
	})

	t.Run("FilterByUserID", func(t *testing.T) {
		// user-00 appears at indices 0, 20, 40, ... = 10 times
		r := execQuery(t, router, sk, `* | where user_id = "user-00" | last 1h | count`)
		assert.InDelta(t, float64(10), countFromResult(t, &r), 0)
	})

	t.Run("FilterByDeviceID", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | where device_id = "dev-00" | last 1h | count`)
		assert.InDelta(t, float64(10), countFromResult(t, &r), 0)
	})

	t.Run("FilterBySessionID", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | where session_id = "sess-0050" | last 1h | count`)
		assert.InDelta(t, float64(1), countFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 2. System field filters
	// -------------------------------------------------------------------

	t.Run("FilterByBrowser", func(t *testing.T) {
		for _, b := range browsers {
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where _browser = "%s" | last 1h | count`, b))
			assert.InDelta(t, float64(countByBrowser[b]), countFromResult(t, &r), 0, "_browser=%s", b)
		}
	})

	t.Run("FilterByOS", func(t *testing.T) {
		for _, o := range oses {
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where _os = "%s" | last 1h | count`, o))
			assert.InDelta(t, float64(countByOS[o]), countFromResult(t, &r), 0, "_os=%s", o)
		}
	})

	t.Run("FilterByDeviceType", func(t *testing.T) {
		for _, d := range devices {
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where _device_type = "%s" | last 1h | count`, d))
			assert.InDelta(t, float64(countByDeviceType[d]), countFromResult(t, &r), 0, "_device_type=%s", d)
		}
	})

	t.Run("FilterByPlatform", func(t *testing.T) {
		for _, p := range platforms {
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where _platform = "%s" | last 1h | count`, p))
			assert.InDelta(t, float64(countByPlatform[p]), countFromResult(t, &r), 0, "_platform=%s", p)
		}
	})

	// -------------------------------------------------------------------
	// 3. Map property filters (event_properties, user_properties)
	// -------------------------------------------------------------------

	t.Run("FilterByEventProp_country", func(t *testing.T) {
		for _, c := range []string{"US", "DE", "JP"} {
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where event_properties.country = "%s" | last 1h | count`, c))
			assert.InDelta(t, float64(countByCountry[c]), countFromResult(t, &r), 0, "country=%s", c)
		}
	})

	t.Run("FilterByEventProp_plan", func(t *testing.T) {
		for _, p := range []string{"free", "pro"} {
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where event_properties.plan = "%s" | last 1h | count`, p))
			assert.InDelta(t, float64(countByPlan[p]), countFromResult(t, &r), 0, "plan=%s", p)
		}
	})

	t.Run("FilterByUserProp_company", func(t *testing.T) {
		// corp-0 = users 0,5,10,15 → indices where userIdx%5==0 → 10 events each × 4 users = 40
		r := execQuery(t, router, sk, `* | where user_properties.company = "corp-0" | last 1h | count`)
		// users 0,5,10,15 each appear 10 times
		assert.InDelta(t, float64(40), countFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 4. Compound filters (AND)
	// -------------------------------------------------------------------

	t.Run("ANDFilter_EventTypeAndBrowser", func(t *testing.T) {
		// Count page_view events from Chrome
		expected := 0
		for i, e := range dataset {
			_ = i
			if e.EventType == "page_view" && e.Browser == browserChrome {
				expected++
			}
		}
		r := execQuery(t, router, sk, `page_view | where _browser = "Chrome" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	t.Run("ANDFilter_EventTypeAndOS", func(t *testing.T) {
		expected := 0
		for _, e := range dataset {
			if e.EventType == "click" && e.OS == "Windows" {
				expected++
			}
		}
		r := execQuery(t, router, sk, `click | where _os = "Windows" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	t.Run("ANDFilter_TripleCondition", func(t *testing.T) {
		expected := 0
		for _, e := range dataset {
			if e.EventType == "signup" && e.Browser == "Safari" && e.OS == osMacOS {
				expected++
			}
		}
		r := execQuery(t, router, sk, `signup | where _browser = "Safari" and _os = "macOS" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	t.Run("ANDFilter_CoreAndMapProp", func(t *testing.T) {
		expected := 0
		for _, e := range dataset {
			if e.EventType == "purchase" && e.EventProps["plan"] == planPro {
				expected++
			}
		}
		r := execQuery(t, router, sk, `purchase | where event_properties.plan = "pro" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 5. Inequality operators: !=, >, <, >=, <=
	// -------------------------------------------------------------------

	t.Run("NotEqual_EventType", func(t *testing.T) {
		// Everything that isn't page_view
		expected := totalEvents - countByType["page_view"]
		r := execQuery(t, router, sk, `* | where event_type != "page_view" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	t.Run("NotEqual_Browser", func(t *testing.T) {
		expected := totalEvents - countByBrowser[browserChrome]
		r := execQuery(t, router, sk, `* | where _browser != "Chrome" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	t.Run("NotEqual_CombinedWithAND", func(t *testing.T) {
		// page_view events NOT from Chrome
		expected := 0
		for _, e := range dataset {
			if e.EventType == "page_view" && e.Browser != browserChrome {
				expected++
			}
		}
		r := execQuery(t, router, sk, `page_view | where _browser != "Chrome" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 6. Aggregations: count, unique, count by, unique by
	// -------------------------------------------------------------------

	t.Run("CountAll", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count`)
		assert.InDelta(t, float64(totalEvents), countFromResult(t, &r), 0)
	})

	t.Run("CountByEventType", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count by event_type`)
		assert.Equal(t, "aggregate", r.Mode)
		assert.Len(t, r.Rows, len(eventTypes))
		rowMap := map[string]float64{}
		for _, row := range r.Rows {
			et := fmt.Sprintf("%v", row["event_type"])
			rowMap[et] = toFloat(row["count"])
		}
		for _, et := range eventTypes {
			assert.InDelta(t, float64(countByType[et]), rowMap[et], 0, "count by event_type=%s", et)
		}
	})

	t.Run("CountByBrowser", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count by _browser`)
		assert.Len(t, r.Rows, len(browsers))
		for _, row := range r.Rows {
			b := fmt.Sprintf("%v", row["_browser"])
			assert.InDelta(t, float64(countByBrowser[b]), toFloat(row["count"]), 0, "count by _browser=%s", b)
		}
	})

	t.Run("CountByMultipleGroupBy", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count by _browser, _os`)
		// 3 browsers × 2 OSes = 6 groups
		assert.Len(t, r.Rows, 6, "expected 6 browser×os groups")
		total := 0.0
		for _, row := range r.Rows {
			total += toFloat(row["count"])
		}
		assert.InDelta(t, float64(totalEvents), total, 0, "group counts should sum to total")
	})

	t.Run("UniqueUsers_Global", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | unique user_id`)
		assert.InDelta(t, float64(len(uniqueUsersGlobal)), uniqueFromResult(t, &r), 0)
	})

	t.Run("UniqueUsers_ByEventType", func(t *testing.T) {
		for _, et := range eventTypes {
			r := execQuery(t, router, sk, fmt.Sprintf(`%s | last 1h | unique user_id`, et))
			assert.InDelta(t, float64(len(uniqueUsersByType[et])), uniqueFromResult(t, &r), 0, "unique users for %s", et)
		}
	})

	t.Run("UniqueSessions", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | unique session_id`)
		assert.InDelta(t, float64(len(uniqueSessionsGlobal)), uniqueFromResult(t, &r), 0)
	})

	t.Run("UniqueUsersGroupByBrowser", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | unique user_id by _browser`)
		assert.Len(t, r.Rows, len(browsers))
		for _, row := range r.Rows {
			cnt := toFloat(row["unique_count"])
			assert.Greater(t, cnt, float64(0))
		}
	})

	// -------------------------------------------------------------------
	// 7. List mode
	// -------------------------------------------------------------------

	t.Run("ListMode_Default", func(t *testing.T) {
		r := execQuery(t, router, sk, `page_view | last 1h | list`)
		assert.Equal(t, "list", r.Mode)
		assert.Len(t, r.Rows, countByType["page_view"])
		// Verify rows have core columns
		for _, row := range r.Rows {
			assert.NotNil(t, row["event_type"])
			assert.NotNil(t, row["user_id"])
			assert.NotNil(t, row["time"])
		}
	})

	t.Run("ListMode_AllEvents", func(t *testing.T) {
		// No filter, should return up to limit (default 100)
		r := execQuery(t, router, sk, `| last 1h | list`)
		assert.Equal(t, "list", r.Mode)
		assert.Len(t, r.Rows, 100, "default limit should cap at 100")
	})

	t.Run("ListMode_WithLimit", func(t *testing.T) {
		body := mustJSON(t, map[string]any{
			"q":      `| last 1h | list`,
			"format": "json",
			"limit":  10,
		})
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/query", bytes.NewReader(body))
		req.Header.Set("X-Api-Key", sk)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var r queryResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &r))
		assert.Len(t, r.Rows, 10)
	})

	t.Run("ListMode_OrderedByTimeDesc", func(t *testing.T) {
		r := execQuery(t, router, sk, `click | last 1h | list`)
		assert.Equal(t, "list", r.Mode)
		// Verify descending time order
		for i := 1; i < len(r.Rows); i++ {
			prev := fmt.Sprintf("%v", r.Rows[i-1]["time"])
			curr := fmt.Sprintf("%v", r.Rows[i]["time"])
			assert.GreaterOrEqual(t, prev, curr, "row %d time should be >= row %d time", i-1, i)
		}
	})

	// -------------------------------------------------------------------
	// 8. No filter (filterless queries)
	// -------------------------------------------------------------------

	t.Run("NoFilter_Count", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count`)
		assert.InDelta(t, float64(totalEvents), countFromResult(t, &r), 0)
	})

	t.Run("NoFilter_CountByOS", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count by _os`)
		assert.Len(t, r.Rows, len(oses))
	})

	t.Run("NoFilter_UniqueUsers", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | unique user_id`)
		assert.InDelta(t, float64(20), uniqueFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 9. Filter with count producing 0 rows
	// -------------------------------------------------------------------

	t.Run("ZeroResults_NonexistentType", func(t *testing.T) {
		r := execQuery(t, router, sk, `does_not_exist | last 1h | count`)
		// aggregate with 0 match — ClickHouse returns 1 row with count=0
		if len(r.Rows) > 0 {
			assert.InDelta(t, float64(0), countFromResult(t, &r), 0)
		}
	})

	t.Run("ZeroResults_NonexistentUser", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | where user_id = "nobody" | last 1h | list`)
		assert.Equal(t, "list", r.Mode)
		assert.Empty(t, r.Rows)
	})

	// -------------------------------------------------------------------
	// 10. Filter + aggregation consistency checks
	// -------------------------------------------------------------------

	t.Run("Consistency_FilteredCountsSumToTotal", func(t *testing.T) {
		total := 0.0
		for _, et := range eventTypes {
			r := execQuery(t, router, sk, fmt.Sprintf(`%s | last 1h | count`, et))
			total += countFromResult(t, &r)
		}
		assert.InDelta(t, float64(totalEvents), total, 0,
			"sum of per-type counts should equal total")
	})

	t.Run("Consistency_GroupByCountsSumToTotal", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count by event_type`)
		total := 0.0
		for _, row := range r.Rows {
			total += toFloat(row["count"])
		}
		assert.InDelta(t, float64(totalEvents), total, 0)
	})

	t.Run("Consistency_NotEqualPlusEqual", func(t *testing.T) {
		rEq := execQuery(t, router, sk, `* | where _browser = "Chrome" | last 1h | count`)
		rNeq := execQuery(t, router, sk, `* | where _browser != "Chrome" | last 1h | count`)
		sum := countFromResult(t, &rEq) + countFromResult(t, &rNeq)
		assert.InDelta(t, float64(totalEvents), sum, 0,
			"equal + not-equal should sum to total")
	})

	// -------------------------------------------------------------------
	// 11. Event properties map access in filter + group by
	// -------------------------------------------------------------------

	t.Run("GroupByEventProp_country", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count by event_properties.country`)
		// We have US, DE, JP
		assert.GreaterOrEqual(t, len(r.Rows), 3, "should have at least 3 countries")
		total := 0.0
		for _, row := range r.Rows {
			total += toFloat(row["count"])
		}
		assert.InDelta(t, float64(totalEvents), total, 0)
	})

	t.Run("FilterAndGroupByProp", func(t *testing.T) {
		// page_view events grouped by plan
		r := execQuery(t, router, sk, `page_view | last 1h | count by event_properties.plan`)
		total := 0.0
		for _, row := range r.Rows {
			total += toFloat(row["count"])
		}
		assert.InDelta(t, float64(countByType["page_view"]), total, 0)
	})

	// -------------------------------------------------------------------
	// 12. Error cases — invalid queries
	// -------------------------------------------------------------------

	t.Run("Error_UnknownField", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `* | where bogus_field = "x" | count`)
	})

	t.Run("Error_BadSyntax", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `* | where event_type = | count`)
	})

	t.Run("Error_EmptyQuery", func(t *testing.T) {
		execQueryExpectError(t, router, sk, ``)
	})

	t.Run("Error_GarbageInput", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `!@#$%^&*`)
	})

	t.Run("Error_IncompleteFilter", func(t *testing.T) {
		// Missing value after operator in where clause
		execQueryExpectError(t, router, sk, `* | where event_type =`)
	})

	// -------------------------------------------------------------------
	// 13. Stress: many ANDs, many group-bys, large result sets
	// -------------------------------------------------------------------

	t.Run("Stress_FourConditionAND", func(t *testing.T) {
		expected := 0
		for _, e := range dataset {
			if e.EventType == "page_view" && e.Browser == browserChrome && e.OS == osMacOS && e.DeviceType == "desktop" {
				expected++
			}
		}
		r := execQuery(t, router, sk,
			`page_view | where _browser = "Chrome" and _os = "macOS" and _device_type = "desktop" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	t.Run("Stress_FiveConditionAND", func(t *testing.T) {
		expected := 0
		for _, e := range dataset {
			if e.EventType == "click" && e.Browser == "Firefox" && e.OS == "Windows" && e.Platform == "web" && e.EventProps["plan"] == planPro {
				expected++
			}
		}
		r := execQuery(t, router, sk,
			`click | where _browser = "Firefox" and _os = "Windows" and _platform = "web" and event_properties.plan = "pro" | last 1h | count`)
		assert.InDelta(t, float64(expected), countFromResult(t, &r), 0)
	})

	t.Run("Stress_GroupByThreeColumns", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count by event_type, _browser, _os`)
		// event_type is i%4, os is i%2 — even types always pair with os[0],
		// odd types with os[1], so only 4×3×1 = 12 distinct combos.
		expectedGroups := map[string]bool{}
		for _, e := range dataset {
			key := e.EventType + "|" + e.Browser + "|" + e.OS
			expectedGroups[key] = true
		}
		assert.Len(t, r.Rows, len(expectedGroups),
			"expected %d distinct (type,browser,os) groups", len(expectedGroups))
		total := 0.0
		for _, row := range r.Rows {
			total += toFloat(row["count"])
		}
		assert.InDelta(t, float64(totalEvents), total, 0)
	})

	// -------------------------------------------------------------------
	// 14. Project isolation — second project sees nothing
	// -------------------------------------------------------------------

	t.Run("Isolation_OtherProjectSeesZero", func(t *testing.T) {
		projectB := createTestProject(t, deps, "Isolated")

		r := execQuery(t, router, projectB.SecretKey, `| last 1h | count`)
		if len(r.Rows) > 0 {
			assert.InDelta(t, float64(0), countFromResult(t, &r), 0,
				"other project must see 0 events from this dataset")
		}
	})

	// -------------------------------------------------------------------
	// 15. Verify count correctness for every page value
	// -------------------------------------------------------------------

	t.Run("FilterByEveryPage", func(t *testing.T) {
		for pg := range 10 {
			pagePath := fmt.Sprintf("/page-%d", pg)
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where event_properties.page = "%s" | last 1h | count`, pagePath))
			assert.InDelta(t, float64(countByPage[pagePath]), countFromResult(t, &r), 0, "page=%s", pagePath)
		}
	})

	// -------------------------------------------------------------------
	// 16. Timestamp filtering — events outside window excluded
	// -------------------------------------------------------------------

	t.Run("TimeWindow_LastMinute", func(t *testing.T) {
		// Our events span the last ~200 seconds, so "last 1m" captures only ~60
		r := execQuery(t, router, sk, `| last 1m | count`)
		cnt := countFromResult(t, &r)
		assert.Greater(t, cnt, float64(0), "should have some events in last minute")
		assert.Less(t, cnt, float64(totalEvents), "should not have all events in last minute")
	})

	t.Run("TimeWindow_Last1h_CapturesAll", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 1h | count`)
		assert.InDelta(t, float64(totalEvents), countFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 17. Deterministic edge cases
	// -------------------------------------------------------------------

	t.Run("Edge_FilterMatchesExactlyOne", func(t *testing.T) {
		// session_id is unique per event
		r := execQuery(t, router, sk, `* | where session_id = "sess-0000" | last 1h | count`)
		assert.InDelta(t, float64(1), countFromResult(t, &r), 0)
	})

	t.Run("Edge_UniqueOnUniqueField", func(t *testing.T) {
		// Each session_id is unique, so unique(session_id) = total count
		r := execQuery(t, router, sk, `| last 1h | unique session_id`)
		assert.InDelta(t, float64(totalEvents), uniqueFromResult(t, &r), 0)
	})

	t.Run("Edge_FilteredListMatchesFilteredCount", func(t *testing.T) {
		et := "signup"
		rCount := execQuery(t, router, sk, fmt.Sprintf(`%s | last 1h | count`, et))
		rList := execQuery(t, router, sk, fmt.Sprintf(`%s | last 1h | list`, et))
		assert.InDelta(t, countFromResult(t, &rCount), float64(len(rList.Rows)), 0,
			"count and list row count should agree")
	})

	t.Run("Edge_CountWithoutTimeRange", func(t *testing.T) {
		// No time range — should still work, returns all events ever
		r := execQuery(t, router, sk, `page_view | count`)
		assert.InDelta(t, float64(countByType["page_view"]), countFromResult(t, &r), 0)
	})

	// -------------------------------------------------------------------
	// 18. Sum / Avg aggregations (typed numeric maps with string fallback)
	// -------------------------------------------------------------------

	t.Run("SumAmountByType", func(t *testing.T) {
		// Sum of event_properties.amount for purchase events
		expectedSum := 0.0
		for _, e := range dataset {
			if e.EventType == "purchase" {
				var amt float64
				fmt.Sscanf(e.EventProps["amount"], "%f", &amt)
				expectedSum += amt
			}
		}
		r := execQuery(t, router, sk, `purchase | last 1h | sum event_properties.amount`)
		require.Len(t, r.Rows, 1)
		actual := toFloat(r.Rows[0]["total"])
		assert.InDelta(t, expectedSum, actual, 0.01, "sum of amounts")
	})

	t.Run("AvgAmount", func(t *testing.T) {
		// Average amount across all events
		expectedSum := 0.0
		for _, e := range dataset {
			var amt float64
			fmt.Sscanf(e.EventProps["amount"], "%f", &amt)
			expectedSum += amt
		}
		expectedAvg := expectedSum / float64(totalEvents)
		r := execQuery(t, router, sk, `| last 1h | avg event_properties.amount`)
		require.Len(t, r.Rows, 1)
		actual := toFloat(r.Rows[0]["average"])
		assert.InDelta(t, expectedAvg, actual, 0.01, "average of amounts")
	})

	t.Run("SumGroupByPlan", func(t *testing.T) {
		expectedByPlan := map[string]float64{}
		for _, e := range dataset {
			var amt float64
			fmt.Sscanf(e.EventProps["amount"], "%f", &amt)
			expectedByPlan[e.EventProps["plan"]] += amt
		}
		r := execQuery(t, router, sk, `| last 1h | sum event_properties.amount by event_properties.plan`)
		require.Len(t, r.Rows, 2, "expected 2 plan groups, columns=%v rows=%v", r.Columns, r.Rows)
		// Find the column name for the plan group-by (ClickHouse may alias it)
		planCol := ""
		for _, c := range r.Columns {
			if c != "total" {
				planCol = c
			}
		}
		require.NotEmpty(t, planCol, "could not find plan column in %v", r.Columns)
		for _, row := range r.Rows {
			plan := fmt.Sprintf("%v", row[planCol])
			actual := toFloat(row["total"])
			assert.InDelta(t, expectedByPlan[plan], actual, 0.01, "sum for plan=%s", plan)
		}
	})

	// -------------------------------------------------------------------
	// 19. Large AND chain combined with list mode
	// -------------------------------------------------------------------

	t.Run("Stress_ANDChainList", func(t *testing.T) {
		expected := 0
		for _, e := range dataset {
			if e.EventType == "page_view" && e.Browser == browserChrome && e.OS == osMacOS &&
				e.DeviceType == "desktop" && e.Platform == "web" {
				expected++
			}
		}
		r := execQuery(t, router, sk,
			`page_view | where _browser = "Chrome" and _os = "macOS" and _device_type = "desktop" and _platform = "web" | last 1h | list`)
		assert.Equal(t, "list", r.Mode)
		assert.Len(t, r.Rows, expected)
	})

	// -------------------------------------------------------------------
	// 20. Cross‑field uniqueness
	// -------------------------------------------------------------------

	t.Run("UniqueDeviceID", func(t *testing.T) {
		uniqueDevices := map[string]bool{}
		for _, e := range dataset {
			uniqueDevices[e.DeviceID] = true
		}
		r := execQuery(t, router, sk, `| last 1h | unique device_id`)
		assert.InDelta(t, float64(len(uniqueDevices)), uniqueFromResult(t, &r), 0)
	})

	t.Run("UniqueUsersByBrowserGroup", func(t *testing.T) {
		// unique user_id grouped by browser
		byBrowser := map[string]map[string]bool{}
		for _, e := range dataset {
			if byBrowser[e.Browser] == nil {
				byBrowser[e.Browser] = map[string]bool{}
			}
			byBrowser[e.Browser][e.UserID] = true
		}
		r := execQuery(t, router, sk, `| last 1h | unique user_id by _browser`)
		assert.Len(t, r.Rows, len(browsers))
		for _, row := range r.Rows {
			b := fmt.Sprintf("%v", row["_browser"])
			cnt := toFloat(row["unique_count"])
			assert.InDelta(t, float64(len(byBrowser[b])), cnt, 0, "unique users for browser=%s", b)
		}
	})

	// -------------------------------------------------------------------
	// 21. Correctness of count > 0 invariants
	// -------------------------------------------------------------------

	t.Run("Invariant_AllBrowsersHaveEvents", func(t *testing.T) {
		for _, b := range browsers {
			r := execQuery(t, router, sk, fmt.Sprintf(`* | where _browser = "%s" | last 1h | count`, b))
			assert.Greater(t, countFromResult(t, &r), float64(0), "browser %s should have events", b)
		}
	})

	t.Run("Invariant_AllEventTypesHaveEvents", func(t *testing.T) {
		for _, et := range eventTypes {
			r := execQuery(t, router, sk, fmt.Sprintf(`%s | last 1h | count`, et))
			assert.Greater(t, countFromResult(t, &r), float64(0), "event_type %s should have events", et)
		}
	})

	// -------------------------------------------------------------------
	// 22. Derived property: math sanity on sum/avg
	// -------------------------------------------------------------------

	t.Run("SumDivCountEqualsAvg", func(t *testing.T) {
		rSum := execQuery(t, router, sk, `| last 1h | sum event_properties.amount`)
		rAvg := execQuery(t, router, sk, `| last 1h | avg event_properties.amount`)
		rCount := execQuery(t, router, sk, `| last 1h | count`)

		s := toFloat(rSum.Rows[0]["total"])
		a := toFloat(rAvg.Rows[0]["average"])
		c := countFromResult(t, &rCount)

		computedAvg := s / c
		assert.InDelta(t, a, computedAvg, 0.01, "sum/count should equal avg")
		assert.False(t, math.IsNaN(a))
	})

	// -------------------------------------------------------------------
	// 23. Latest value per entity
	// -------------------------------------------------------------------

	t.Run("LatestValuePerUser", func(t *testing.T) {
		latestEvents := []eventSpec{
			{
				EventType: "theme_changed", UserID: "latest-u1", DeviceID: "latest-d1",
				EventProps: map[string]string{"theme": "light"}, Time: baseTime.Add(-50 * time.Minute),
			},
			{
				EventType: "theme_changed", UserID: "latest-u1", DeviceID: "latest-d1",
				EventProps: map[string]string{"theme": "dark"}, Time: baseTime.Add(-40 * time.Minute),
			},
			{
				EventType: "theme_changed", UserID: "latest-u2", DeviceID: "latest-d2",
				EventProps: map[string]string{"theme": "dark"}, Time: baseTime.Add(-30 * time.Minute),
			},
			{
				EventType: "theme_changed", UserID: "latest-u2", DeviceID: "latest-d2",
				EventProps: map[string]string{"theme": "light"}, Time: baseTime.Add(-20 * time.Minute),
			},
			{
				EventType: "theme_changed", UserID: "latest-u3", DeviceID: "latest-d3",
				EventProps: map[string]string{"theme": "dark"}, Time: baseTime.Add(-10 * time.Minute),
			},
			{
				EventType: "theme_changed", DeviceID: "latest-anon-dev",
				EventProps: map[string]string{"theme": "light"}, Time: baseTime.Add(-5 * time.Minute),
			},
			{
				EventType: "score_updated", UserID: "latest-u1", DeviceID: "latest-d1",
				EventProps: map[string]string{"score": "10"}, Time: baseTime.Add(-50 * time.Minute),
			},
			{
				EventType: "score_updated", UserID: "latest-u1", DeviceID: "latest-d1",
				EventProps: map[string]string{"score": "15"}, Time: baseTime.Add(-40 * time.Minute),
			},
			{
				EventType: "score_updated", UserID: "latest-u2", DeviceID: "latest-d2",
				EventProps: map[string]string{"score": "5"}, Time: baseTime.Add(-30 * time.Minute),
			},
			{
				EventType: "score_updated", UserID: "latest-u3", DeviceID: "latest-d3",
				EventProps: map[string]string{"score": "oops"}, Time: baseTime.Add(-20 * time.Minute),
			},
			{
				EventType: "score_updated", UserID: "latest-u3", DeviceID: "latest-d3",
				EventProps: map[string]string{"score": "25"}, Time: baseTime.Add(-10 * time.Minute),
			},
			{
				EventType: "score_updated", UserID: "latest-u4", DeviceID: "latest-d4",
				EventProps: map[string]string{"score": "oops"}, Time: baseTime.Add(-5 * time.Minute),
			},
		}
		insertEvents(t, deps, project.ID, latestEvents)
		insertDeviceUserMaps(t, deps, project.ID, []deviceUserMapping{{DeviceID: "latest-anon-dev", UserID: "latest-u4"}})

		r := execQuery(t, router, sk, `theme_changed | last 1h | latest event_properties.theme | count by last_value | sort last_value asc`)
		assert.Equal(t, "latest_aggregate", r.Mode)
		require.Len(t, r.Rows, 2)
		counts := map[string]float64{}
		for _, row := range r.Rows {
			counts[fmt.Sprintf("%v", row["last_value"])] = toFloat(row["count"])
		}
		assert.InDelta(t, 2, counts["dark"], 0)
		assert.InDelta(t, 2, counts["light"], 0)

		list := execQuery(t, router, sk, `theme_changed | last 1h | latest event_properties.theme | list | sort entity asc`)
		assert.Equal(t, "latest", list.Mode)
		require.Len(t, list.Rows, 4)
		assert.Contains(t, list.Columns, "entity")
		assert.Contains(t, list.Columns, "last_value")
		assert.Contains(t, list.Columns, "set_at")

		unique := execQuery(t, router, sk, `theme_changed | last 1h | latest event_properties.theme | unique`)
		assert.Equal(t, "latest_aggregate", unique.Mode)
		require.Len(t, unique.Rows, 1)
		assert.InDelta(t, 4, toFloat(unique.Rows[0]["unique_count"]), 0)

		avg := execQuery(t, router, sk, `score_updated | last 1h | latest event_properties.score | avg last_value`)
		assert.Equal(t, "latest_aggregate", avg.Mode)
		require.Len(t, avg.Rows, 1)
		assert.InDelta(t, 15, toFloat(avg.Rows[0]["average"]), 0.001)
	})
}
