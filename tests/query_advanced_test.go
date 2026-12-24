package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Shared dataset for advanced query tests
//
// This builds a realistic multi-user, multi-session, multi-event dataset
// that exercises funnels, retention, paths, sessions, user lookup, formulas,
// and all new operators/aggregations.
//
// Timeline: 5 users over 14 days.
// Each user follows a journey: page_view -> signup -> activate -> purchase
// Some users drop off at different stages. Sessions are assigned per-day.
// ---------------------------------------------------------------------------

func buildAdvancedDataset(baseTime time.Time) []eventSpec {
	var events []eventSpec
	day := 24 * time.Hour

	// Define 5 users with different journeys
	// user-01: full funnel (page_view -> signup -> activate -> purchase), active days 0-13
	// user-02: partial funnel (page_view -> signup -> activate), active days 0-10
	// user-03: partial funnel (page_view -> signup), active days 0-7
	// user-04: page_view only, active days 0-3
	// user-05: full funnel, active days 2-13 (different cohort start)

	users := []struct { //nolint:govet // fieldalignment: positional literals depend on field order
		id       string
		journey  []string
		startDay int
		endDay   int
		platform string
		browser  string
		os       string
	}{
		{"user-01", []string{"page_view", "signup", "activate", "purchase"}, 0, 13, "web", "Chrome", "macOS"},
		{"user-02", []string{"page_view", "signup", "activate"}, 0, 10, "web", "Firefox", "Windows"},
		{"user-03", []string{"page_view", "signup"}, 0, 7, "ios", "Safari", "iOS"},
		{"user-04", []string{"page_view"}, 0, 3, "web", "Chrome", "Windows"},
		{"user-05", []string{"page_view", "signup", "activate", "purchase"}, 2, 13, "android", "Chrome", "Android"},
	}

	eventIdx := 0
	for _, u := range users {
		// Journey events: one per day starting at startDay
		for i, eventType := range u.journey {
			eventDay := u.startDay + i
			eventTime := baseTime.Add(-time.Duration(14-eventDay) * day).Add(time.Duration(i) * time.Hour)
			sessionID := fmt.Sprintf("sess-%s-d%d", u.id, eventDay)

			amount := strconv.Itoa((eventIdx + 1) * 100)
			// Map event types to distinct pages so paths-by-field tests see different _path values.
			// Include numeric IDs in purchase URLs so _path_clean can normalize them.
			pageURLs := map[string]string{
				"page_view": "https://example.com/home",
				"signup":    "https://example.com/signup",
				"activate":  "https://example.com/activate",
				"purchase":  fmt.Sprintf("https://example.com/purchase/%d", 1000+eventIdx),
			}
			pageURL := pageURLs[eventType]
			if pageURL == "" {
				pageURL = "https://example.com/" + eventType
			}
			events = append(events, eventSpec{
				EventType:  eventType,
				UserID:     u.id,
				DeviceID:   fmt.Sprintf("dev-%s", u.id),
				SessionID:  sessionID,
				Browser:    u.browser,
				BrowserVer: "100",
				OS:         u.os,
				OSVer:      "14",
				DeviceType: "desktop",
				Platform:   u.platform,
				Library:    "sdk-v1",
				IP:         "10.0.0.1",
				EventProps: map[string]string{
					"url":     pageURL,
					"page":    "/home",
					"amount":  amount,
					"country": "US",
					"plan":    "free",
				},
				UserProps: map[string]string{
					"company": fmt.Sprintf("corp-%s", u.id),
					"role":    "user",
				},
				Time: eventTime,
			})
			eventIdx++
		}

		// Return visits: additional page_views on subsequent days (for retention)
		for d := u.startDay + len(u.journey); d <= u.endDay; d++ {
			eventTime := baseTime.Add(-time.Duration(14-d) * day).Add(2 * time.Hour)
			sessionID := fmt.Sprintf("sess-%s-d%d", u.id, d)

			events = append(events, eventSpec{
				EventType:  "page_view",
				UserID:     u.id,
				DeviceID:   fmt.Sprintf("dev-%s", u.id),
				SessionID:  sessionID,
				Browser:    u.browser,
				BrowserVer: "100",
				OS:         u.os,
				OSVer:      "14",
				DeviceType: "desktop",
				Platform:   u.platform,
				Library:    "sdk-v1",
				IP:         "10.0.0.1",
				EventProps: map[string]string{
					"url":     fmt.Sprintf("https://example.com/page-%d", d%5),
					"page":    fmt.Sprintf("/page-%d", d%5),
					"amount":  "0",
					"country": "US",
					"plan":    "free",
				},
				UserProps: map[string]string{
					"company": fmt.Sprintf("corp-%s", u.id),
					"role":    "user",
				},
				Time: eventTime,
			})
			eventIdx++

			// Add a second event in the same session for session duration testing
			events = append(events, eventSpec{
				EventType:  "click",
				UserID:     u.id,
				DeviceID:   fmt.Sprintf("dev-%s", u.id),
				SessionID:  sessionID,
				Browser:    u.browser,
				BrowserVer: "100",
				OS:         u.os,
				OSVer:      "14",
				DeviceType: "desktop",
				Platform:   u.platform,
				Library:    "sdk-v1",
				IP:         "10.0.0.1",
				EventProps: map[string]string{
					"url":     fmt.Sprintf("https://example.com/page-%d", d%5),
					"page":    fmt.Sprintf("/page-%d", d%5),
					"amount":  "50",
					"country": "US",
					"plan":    "free",
				},
				UserProps: map[string]string{
					"company": fmt.Sprintf("corp-%s", u.id),
					"role":    "user",
				},
				Time: eventTime.Add(30 * time.Second),
			})
			eventIdx++
		}
	}

	return events
}

// insertEventsForAdvanced inserts the dataset into both events and events_by_user
// (via the materialized view) using direct ClickHouse batch insert.
func insertEventsForAdvanced(t *testing.T, deps *testDeps, projectID string, events []eventSpec) {
	t.Helper()
	// Use the same insertEvents helper from query_language_test.go
	insertEvents(t, deps, projectID, events)
	// Give MV a moment to populate
	time.Sleep(500 * time.Millisecond)
}

// ---------------------------------------------------------------------------
// Test: Funnels
// ---------------------------------------------------------------------------

func TestAdvanced_Funnels(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("BasicFunnel", func(t *testing.T) {
		// funnel page_view -> signup -> activate -> purchase
		// user-01: completes all 4 steps (level=4)
		// user-02: completes 3 (level=3)
		// user-03: completes 2 (level=2)
		// user-04: completes 1 (level=1)
		// user-05: completes all 4 (level=4)
		r := execQuery(t, router, sk, `funnel page_view -> signup -> activate -> purchase | last 30d`)
		assert.Equal(t, "funnel", r.Mode)
		assert.Equal(t, []any{"page_view", "signup", "activate", "purchase"}, r.Metadata["funnel_steps"])
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have funnel results")

		// Aggregate users by level
		levelCounts := map[float64]float64{}
		for _, row := range r.Rows {
			level := toFloat(row["level"])
			users := toFloat(row["users"])
			levelCounts[level] += users
		}

		// All 5 users reached level >= 1 (page_view)
		totalReached1 := float64(0)
		for level, users := range levelCounts {
			if level >= 1 {
				totalReached1 += users
			}
		}
		assert.InDelta(t, float64(5), totalReached1, 0, "5 users should reach step 1")

		// 3 users reached level >= 3 (activate): user-01, user-02, user-05
		totalReached3 := float64(0)
		for level, users := range levelCounts {
			if level >= 3 {
				totalReached3 += users
			}
		}
		assert.InDelta(t, float64(3), totalReached3, 0, "3 users should reach step 3 (activate)")

		// 2 users reached level 4 (purchase): user-01, user-05
		assert.InDelta(t, float64(2), levelCounts[4], 0, "2 users should complete all 4 steps")
	})

	t.Run("FunnelWithWindow", func(t *testing.T) {
		// With a very short window, fewer users should complete
		r := execQuery(t, router, sk, `funnel page_view -> signup -> activate -> purchase | last 30d | window 1h`)
		assert.Equal(t, "funnel", r.Mode)
		// With 1h window, users whose events are >1h apart won't complete
		// Each journey event is 1 hour apart per step, so this should still work
		// but edge cases may reduce completions
		require.GreaterOrEqual(t, len(r.Rows), 1)
	})

	t.Run("FunnelWithBreakdown", func(t *testing.T) {
		// Break down by platform
		r := execQuery(t, router, sk, `funnel page_view -> signup -> activate -> purchase | last 30d | by _platform`)
		assert.Equal(t, "funnel", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have breakdown results")

		// Check that platform column exists in results
		hasPlatform := false
		for _, row := range r.Rows {
			if _, ok := row["_platform"]; ok {
				hasPlatform = true
				break
			}
		}
		assert.True(t, hasPlatform, "results should include _platform breakdown column")
	})

	t.Run("FunnelTwoSteps", func(t *testing.T) {
		// Simpler 2-step funnel
		r := execQuery(t, router, sk, `funnel page_view -> signup | last 30d`)
		assert.Equal(t, "funnel", r.Mode)

		levelCounts := map[float64]float64{}
		for _, row := range r.Rows {
			level := toFloat(row["level"])
			users := toFloat(row["users"])
			levelCounts[level] += users
		}
		// All 5 users have page_view
		totalReached1 := float64(0)
		for level, users := range levelCounts {
			if level >= 1 {
				totalReached1 += users
			}
		}
		assert.InDelta(t, float64(5), totalReached1, 0)

		// 4 users signed up (user-01, user-02, user-03, user-05)
		assert.InDelta(t, float64(4), levelCounts[2], 0, "4 users should complete signup")
	})

	t.Run("FunnelWithWhereFilter", func(t *testing.T) {
		// Filter funnel to only web platform
		r := execQuery(t, router, sk, `funnel page_view -> signup -> activate | last 30d | where _platform = "web"`)
		assert.Equal(t, "funnel", r.Mode)

		// Web users: user-01 (full), user-02 (full 3 steps), user-04 (page_view only)
		levelCounts := map[float64]float64{}
		for _, row := range r.Rows {
			level := toFloat(row["level"])
			users := toFloat(row["users"])
			levelCounts[level] += users
		}
		totalReached1 := float64(0)
		for level, users := range levelCounts {
			if level >= 1 {
				totalReached1 += users
			}
		}
		assert.InDelta(t, float64(3), totalReached1, 0, "3 web users should reach step 1")
	})
}

func TestAdvanced_FunnelExcludeBetweenSteps(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App
	base := time.Now().UTC().Add(-2 * time.Hour)

	insertEventsForAdvanced(t, deps, project.ID, []eventSpec{
		{
			EventType: "signup", UserID: "u-good", DeviceID: "d-good", SessionID: "s-good",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.1",
			EventProps: map[string]string{}, UserProps: map[string]string{}, Time: base,
		},
		{
			EventType: "purchase", UserID: "u-good", DeviceID: "d-good", SessionID: "s-good",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.1",
			EventProps: map[string]string{}, UserProps: map[string]string{}, Time: base.Add(1 * time.Hour),
		},
		{
			EventType: "signup", UserID: "u-bad", DeviceID: "d-bad", SessionID: "s-bad",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.2",
			EventProps: map[string]string{}, UserProps: map[string]string{}, Time: base,
		},
		{
			EventType: "support_ticket", UserID: "u-bad", DeviceID: "d-bad", SessionID: "s-bad",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.2",
			EventProps: map[string]string{}, UserProps: map[string]string{}, Time: base.Add(30 * time.Minute),
		},
		{
			EventType: "purchase", UserID: "u-bad", DeviceID: "d-bad", SessionID: "s-bad",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.2",
			EventProps: map[string]string{}, UserProps: map[string]string{}, Time: base.Add(1 * time.Hour),
		},
		{
			EventType: "signup", UserID: "u-drop", DeviceID: "d-drop", SessionID: "s-drop",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.3",
			EventProps: map[string]string{}, UserProps: map[string]string{}, Time: base,
		},
	})

	r := execQuery(t, router, project.SecretKey, `funnel signup -> purchase exclude support_ticket | last 7d | window 7d`)
	assert.Equal(t, "funnel", r.Mode)
	require.GreaterOrEqual(t, len(r.Rows), 1)

	levelCounts := map[float64]float64{}
	for _, row := range r.Rows {
		levelCounts[toFloat(row["level"])] += toFloat(row["users"])
	}
	assert.InDelta(t, float64(1), levelCounts[2], 0, "only one user should complete step 2")
	assert.InDelta(t, float64(2), levelCounts[1], 0, "excluded or dropped users should remain at step 1")
}

// ---------------------------------------------------------------------------
// Test: Retention
// ---------------------------------------------------------------------------

func TestAdvanced_Retention(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("BasicRetention", func(t *testing.T) {
		// Retention based on signup cohort
		r := execQuery(t, router, sk, `retention signup | last 30d | by day`)
		assert.Equal(t, "retention", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have retention cohorts")

		// Check we have cohort_size column
		hasCohortSize := false
		for _, row := range r.Rows {
			if _, ok := row["cohort_size"]; ok {
				hasCohortSize = true
				break
			}
		}
		assert.True(t, hasCohortSize, "retention should include cohort_size")
	})

	t.Run("RetentionWithReturnEvent", func(t *testing.T) {
		// Retention: signup cohort, returning purchase
		r := execQuery(t, router, sk, `retention signup returning purchase | last 30d | by day`)
		assert.Equal(t, "retention", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
	})

	t.Run("RetentionWeeklyDefault", func(t *testing.T) {
		// No explicit granularity: defaults to week
		r := execQuery(t, router, sk, `retention page_view | last 30d`)
		assert.Equal(t, "retention", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
		// Should have cohort_week column
		hasCohortWeek := false
		for _, row := range r.Rows {
			if _, ok := row["cohort_week"]; ok {
				hasCohortWeek = true
				break
			}
		}
		assert.True(t, hasCohortWeek, "default retention should use weekly cohorts (cohort_week)")
	})

	t.Run("RetentionMonthly", func(t *testing.T) {
		r := execQuery(t, router, sk, `retention page_view | last 90d | by month`)
		assert.Equal(t, "retention", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
	})
}

// ---------------------------------------------------------------------------
// Test: Paths
// ---------------------------------------------------------------------------

func TestAdvanced_Paths(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("PathsFromPageView", func(t *testing.T) {
		// What do users do after page_view?
		r := execQuery(t, router, sk, `paths from page_view | last 30d`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have path results")

		// Verify columns
		for _, row := range r.Rows {
			assert.NotNil(t, row["path"], "should have path column")
			assert.NotNil(t, row["users"], "should have users column")
		}
	})

	t.Run("PathsToPurchase", func(t *testing.T) {
		// What leads to purchase?
		r := execQuery(t, router, sk, `paths to purchase | last 30d`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		// Only 2 users purchased (user-01, user-05), so users counts should be small
		totalUsers := float64(0)
		for _, row := range r.Rows {
			totalUsers += toFloat(row["users"])
		}
		assert.LessOrEqual(t, totalUsers, float64(10), "should not have too many path entries for 2 purchasers")
	})

	t.Run("PathsFromSignup", func(t *testing.T) {
		r := execQuery(t, router, sk, `paths from signup | last 30d`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
	})

	t.Run("PathsWithDepth", func(t *testing.T) {
		r := execQuery(t, router, sk, `paths from page_view | last 30d | depth 3`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
	})

	t.Run("PathsWithLimit", func(t *testing.T) {
		r := execQuery(t, router, sk, `paths from page_view | last 30d | limit 5`)
		assert.Equal(t, "path", r.Mode)
		assert.LessOrEqual(t, len(r.Rows), 5)
	})

	t.Run("PathsByField_Path", func(t *testing.T) {
		// Paths by _path should show URL paths instead of event_type names.
		r := execQuery(t, router, sk, `paths from page_view | last 30d | by _path`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have path results")

		// Path arrays should contain URL paths (e.g. /home, /signup) not event type names.
		foundURLPath := false
		for _, row := range r.Rows {
			pathVal := fmt.Sprintf("%v", row["path"])
			if strings.Contains(pathVal, "/home") || strings.Contains(pathVal, "/signup") ||
				strings.Contains(pathVal, "/page-") || strings.Contains(pathVal, "/activate") {
				foundURLPath = true
				break
			}
		}
		assert.True(t, foundURLPath, "paths by _path should contain URL paths like /home, /signup, etc.")
	})

	t.Run("PathsByField_EventProperties", func(t *testing.T) {
		// Paths by event_properties.country should use the property value as node labels.
		r := execQuery(t, router, sk, `paths from page_view | last 30d | by event_properties.country`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have path results")

		// All users have country=US, so paths should contain "US" values.
		foundCountry := false
		for _, row := range r.Rows {
			pathVal := fmt.Sprintf("%v", row["path"])
			if strings.Contains(pathVal, "US") {
				foundCountry = true
				break
			}
		}
		assert.True(t, foundCountry, "paths by event_properties.country should contain 'US'")
	})

	t.Run("PathsByField_ToDirection", func(t *testing.T) {
		// Paths to purchase with by _path should work in the "to" direction.
		r := execQuery(t, router, sk, `paths to purchase | last 30d | by _path`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have path results")
	})

	t.Run("PathsByField_PathClean", func(t *testing.T) {
		// Paths by _path_clean should use the normalized path as node labels.
		// All page_view events have /home as their URL, so the first node should be /home.
		r := execQuery(t, router, sk, `paths from page_view | last 30d | by _path_clean`)
		assert.Equal(t, "path", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have path results")

		// Verify node labels are path-like strings (not event type names).
		foundPathNode := false
		for _, row := range r.Rows {
			pathVal := fmt.Sprintf("%v", row["path"])
			if strings.Contains(pathVal, "/home") || strings.Contains(pathVal, "/signup") ||
				strings.Contains(pathVal, "/activate") || strings.Contains(pathVal, "{id}") {
				foundPathNode = true
				break
			}
		}
		assert.True(t, foundPathNode, "paths by _path_clean should use path values as node labels")
	})
}

// ---------------------------------------------------------------------------
// Test: _path_clean grouping
// ---------------------------------------------------------------------------

func TestAdvanced_PathClean(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("CountByPathClean", func(t *testing.T) {
		// purchase events have /purchase/<id> URLs, so _path_clean should group them.
		r := execQuery(t, router, sk, `purchase | last 30d | count by _path_clean`)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		foundGrouped := false
		for _, row := range r.Rows {
			if fmt.Sprintf("%v", row["_path_clean"]) == "/purchase/{id}" {
				foundGrouped = true
				break
			}
		}
		assert.True(t, foundGrouped, "count by _path_clean should group /purchase/<number> as /purchase/{id}")
	})

	t.Run("FilterByPathClean", func(t *testing.T) {
		// Filter events where _path_clean = /purchase/{id}.
		r := execQuery(t, router, sk, `* | last 30d | where _path_clean = "/purchase/{id}" | count`)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		countVal := fmt.Sprintf("%v", r.Rows[0]["count"])
		assert.NotEqual(t, "0", countVal, "should find events with normalized purchase path")
	})

	t.Run("FieldsDiscovery_IncludesPathClean", func(t *testing.T) {
		// The fields source should include _path_clean.
		r := execQuery(t, router, sk, `fields | last 7d`)
		foundPathClean := false
		for _, row := range r.Rows {
			if fmt.Sprintf("%v", row["field"]) == "_path_clean" {
				foundPathClean = true
				break
			}
		}
		assert.True(t, foundPathClean, "fields discovery should include _path_clean")
	})
}

// ---------------------------------------------------------------------------
// Test: Sessions
// ---------------------------------------------------------------------------

func TestAdvanced_Sessions(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("BasicSessions", func(t *testing.T) {
		r := execQuery(t, router, sk, `sessions | last 30d`)
		assert.Equal(t, "session", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have session results")

		// Check expected columns
		for _, row := range r.Rows {
			assert.NotNil(t, row["sessions"], "should have sessions column")
			assert.NotNil(t, row["avg_duration"], "should have avg_duration column")
			assert.NotNil(t, row["avg_events"], "should have avg_events column")
		}
	})

	t.Run("SessionsHavePositiveMetrics", func(t *testing.T) {
		r := execQuery(t, router, sk, `sessions | last 30d`)

		totalSessions := float64(0)
		for _, row := range r.Rows {
			totalSessions += toFloat(row["sessions"])
		}
		assert.Greater(t, totalSessions, float64(0), "should have at least some sessions")
	})

	t.Run("SessionsWithEventCountFilter", func(t *testing.T) {
		r := execQuery(t, router, sk, `sessions | last 30d | where session.event_count >= "2"`)
		assert.Equal(t, "session", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
	})

	t.Run("SessionsDailyMetrics", func(t *testing.T) {
		// sessions default to daily grouping, verify we get time-bucketed results
		r := execQuery(t, router, sk, `sessions | last 30d`)
		assert.Equal(t, "session", r.Mode)

		// Should have a day column since sessions default to "count by day"
		hasDay := false
		for _, row := range r.Rows {
			if _, ok := row["day"]; ok {
				hasDay = true
				break
			}
		}
		assert.True(t, hasDay, "sessions should default to daily grouping")
	})

	t.Run("ExplicitSessionsCountByDay", func(t *testing.T) {
		r := execQuery(t, router, sk, `sessions | last 30d | count by day`)
		assert.Equal(t, "session", r.Mode)
		require.NotEmpty(t, r.Rows)
		assert.Contains(t, r.Rows[0], "day")
		assert.Contains(t, r.Rows[0], "count")
		assert.Positive(t, r.RowsScanned)
	})
}

// ---------------------------------------------------------------------------
// Test: User Lookup
// ---------------------------------------------------------------------------

func TestAdvanced_UserLookup(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("UserEvents", func(t *testing.T) {
		// Look up user-01's events
		r := execQuery(t, router, sk, `user "user-01" | last 30d`)
		assert.Equal(t, "user", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "user-01 should have events")

		// All events should belong to user-01
		for _, row := range r.Rows {
			uid := fmt.Sprintf("%v", row["user_id"])
			assert.Equal(t, "user-01", uid, "all events should belong to user-01")
		}
	})

	t.Run("UserWithAggregation", func(t *testing.T) {
		// Count events for a specific user
		r := execQuery(t, router, sk, `user "user-01" | last 30d | count`)
		assert.Equal(t, "aggregate", r.Mode)
		cnt := countFromResult(t, &r)
		assert.Greater(t, cnt, float64(0), "user-01 should have a positive event count")
	})

	t.Run("UserCountByEventType", func(t *testing.T) {
		r := execQuery(t, router, sk, `user "user-01" | last 30d | count by event_type`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		// user-01 should have page_view, signup, activate, purchase, click
		eventTypes := map[string]bool{}
		for _, row := range r.Rows {
			et := fmt.Sprintf("%v", row["event_type"])
			eventTypes[et] = true
		}
		assert.True(t, eventTypes["page_view"], "user-01 should have page_view events")
		assert.True(t, eventTypes["signup"], "user-01 should have signup event")
	})

	t.Run("UserNonexistent", func(t *testing.T) {
		r := execQuery(t, router, sk, `user "nonexistent-user-xyz" | last 30d`)
		assert.Equal(t, "user", r.Mode)
		assert.Empty(t, r.Rows, "nonexistent user should have no events")
	})

	t.Run("UserTimeOrdering", func(t *testing.T) {
		// Events should be ordered by time DESC
		r := execQuery(t, router, sk, `user "user-02" | last 30d`)
		assert.Equal(t, "user", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 2)

		for i := 1; i < len(r.Rows); i++ {
			prev := fmt.Sprintf("%v", r.Rows[i-1]["time"])
			curr := fmt.Sprintf("%v", r.Rows[i]["time"])
			assert.GreaterOrEqual(t, prev, curr, "events should be in descending time order")
		}
	})
}

// ---------------------------------------------------------------------------
// Test: Formulas
// ---------------------------------------------------------------------------

func TestAdvanced_Formulas(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("ConversionRate", func(t *testing.T) {
		// count(purchase) / count(signup)
		r := execQuery(t, router, sk, `formula count(purchase) / count(signup) | last 30d`)
		assert.Equal(t, "formula", r.Mode)
		require.Len(t, r.Rows, 1)

		value := toFloat(r.Rows[0]["value"])
		// 2 purchases / 4 signups = 0.5
		assert.InDelta(t, 0.5, value, 0.01, "conversion rate should be ~0.5")
	})

	t.Run("FormulaDifference", func(t *testing.T) {
		// count(page_view) - count(purchase)
		r := execQuery(t, router, sk, `formula count(page_view) - count(purchase) | last 30d`)
		assert.Equal(t, "formula", r.Mode)
		require.Len(t, r.Rows, 1)

		value := toFloat(r.Rows[0]["value"])
		// Should be positive: way more page_views than purchases
		assert.Greater(t, value, float64(0), "page_views minus purchases should be positive")
	})

	t.Run("FormulaUnique", func(t *testing.T) {
		// unique(signup) / unique(page_view) — unique user ratio
		r := execQuery(t, router, sk, `formula unique(signup) / unique(page_view) | last 30d`)
		assert.Equal(t, "formula", r.Mode)
		require.Len(t, r.Rows, 1)

		value := toFloat(r.Rows[0]["value"])
		// 4 unique signups / 5 unique page_view users = 0.8
		assert.InDelta(t, 0.8, value, 0.01, "unique signup/page_view ratio should be 0.8")
	})

	t.Run("FormulaWithSum", func(t *testing.T) {
		// sum(purchase, event_properties.amount) / count(purchase)
		r := execQuery(t, router, sk, `formula sum(purchase, event_properties.amount) / count(purchase) | last 30d`)
		assert.Equal(t, "formula", r.Mode)
		require.Len(t, r.Rows, 1)

		value := toFloat(r.Rows[0]["value"])
		assert.Greater(t, value, float64(0), "avg purchase amount should be positive")
		assert.False(t, math.IsNaN(value), "should not be NaN")
		assert.False(t, math.IsInf(value, 0), "should not be Inf")
	})

	t.Run("FormulaMultiply", func(t *testing.T) {
		// count(page_view) * count(click) — just test the multiply op works
		r := execQuery(t, router, sk, `formula count(page_view) * count(click) | last 30d`)
		assert.Equal(t, "formula", r.Mode)
		require.Len(t, r.Rows, 1)

		value := toFloat(r.Rows[0]["value"])
		assert.Greater(t, value, float64(0), "product of counts should be positive")
	})

	t.Run("FormulaAddition", func(t *testing.T) {
		// count(signup) + count(purchase)
		r := execQuery(t, router, sk, `formula count(signup) + count(purchase) | last 30d`)
		assert.Equal(t, "formula", r.Mode)
		require.Len(t, r.Rows, 1)

		value := toFloat(r.Rows[0]["value"])
		// 4 signups + 2 purchases = 6
		assert.InDelta(t, float64(6), value, 0, "sum of signup + purchase counts should be 6")
	})

	t.Run("FormulaConsistencyWithEventQueries", func(t *testing.T) {
		// Verify formula count matches direct event count
		rFormula := execQuery(t, router, sk, `formula count(signup) + count(purchase) | last 30d`)
		rSignup := execQuery(t, router, sk, `signup | last 30d | count`)
		rPurchase := execQuery(t, router, sk, `purchase | last 30d | count`)

		formulaVal := toFloat(rFormula.Rows[0]["value"])
		directSum := countFromResult(t, &rSignup) + countFromResult(t, &rPurchase)
		assert.InDelta(t, directSum, formulaVal, 0,
			"formula count(signup)+count(purchase) should match sum of individual counts")
	})
}

// ---------------------------------------------------------------------------
// Test: New Aggregate Functions (min, max, median, p90, p95, p99)
// ---------------------------------------------------------------------------

func TestAdvanced_Aggregations(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("MinAmount", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | min event_properties.amount`)
		assert.Equal(t, "aggregate", r.Mode)
		require.Len(t, r.Rows, 1)
		minVal := toFloat(r.Rows[0]["min_value"])
		assert.GreaterOrEqual(t, minVal, float64(0), "min should be >= 0")
	})

	t.Run("MaxAmount", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | max event_properties.amount`)
		assert.Equal(t, "aggregate", r.Mode)
		require.Len(t, r.Rows, 1)
		maxVal := toFloat(r.Rows[0]["max_value"])
		assert.Greater(t, maxVal, float64(0), "max should be > 0")
	})

	t.Run("MinLessThanMax", func(t *testing.T) {
		rMin := execQuery(t, router, sk, `* | last 30d | min event_properties.amount`)
		rMax := execQuery(t, router, sk, `* | last 30d | max event_properties.amount`)

		minVal := toFloat(rMin.Rows[0]["min_value"])
		maxVal := toFloat(rMax.Rows[0]["max_value"])
		assert.LessOrEqual(t, minVal, maxVal, "min should be <= max")
	})

	t.Run("MedianAmount", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | median event_properties.amount`)
		assert.Equal(t, "aggregate", r.Mode)
		require.Len(t, r.Rows, 1)
		medianVal := toFloat(r.Rows[0]["median_value"])
		assert.GreaterOrEqual(t, medianVal, float64(0), "median should be >= 0")
	})

	t.Run("MedianBetweenMinAndMax", func(t *testing.T) {
		rMin := execQuery(t, router, sk, `* | last 30d | min event_properties.amount`)
		rMax := execQuery(t, router, sk, `* | last 30d | max event_properties.amount`)
		rMed := execQuery(t, router, sk, `* | last 30d | median event_properties.amount`)

		minVal := toFloat(rMin.Rows[0]["min_value"])
		maxVal := toFloat(rMax.Rows[0]["max_value"])
		medVal := toFloat(rMed.Rows[0]["median_value"])
		assert.GreaterOrEqual(t, medVal, minVal, "median should be >= min")
		assert.LessOrEqual(t, medVal, maxVal, "median should be <= max")
	})

	t.Run("P90Amount", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | p90 event_properties.amount`)
		assert.Equal(t, "aggregate", r.Mode)
		require.Len(t, r.Rows, 1)
		p90Val := toFloat(r.Rows[0]["p90"])
		assert.GreaterOrEqual(t, p90Val, float64(0))
	})

	t.Run("P95Amount", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | p95 event_properties.amount`)
		assert.Equal(t, "aggregate", r.Mode)
		require.Len(t, r.Rows, 1)
		p95Val := toFloat(r.Rows[0]["p95"])
		assert.GreaterOrEqual(t, p95Val, float64(0))
	})

	t.Run("P99Amount", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | p99 event_properties.amount`)
		assert.Equal(t, "aggregate", r.Mode)
		require.Len(t, r.Rows, 1)
		p99Val := toFloat(r.Rows[0]["p99"])
		assert.GreaterOrEqual(t, p99Val, float64(0))
	})

	t.Run("PercentileOrdering", func(t *testing.T) {
		rMed := execQuery(t, router, sk, `* | last 30d | median event_properties.amount`)
		rP90 := execQuery(t, router, sk, `* | last 30d | p90 event_properties.amount`)
		rP95 := execQuery(t, router, sk, `* | last 30d | p95 event_properties.amount`)
		rP99 := execQuery(t, router, sk, `* | last 30d | p99 event_properties.amount`)

		medVal := toFloat(rMed.Rows[0]["median_value"])
		p90Val := toFloat(rP90.Rows[0]["p90"])
		p95Val := toFloat(rP95.Rows[0]["p95"])
		p99Val := toFloat(rP99.Rows[0]["p99"])

		assert.LessOrEqual(t, medVal, p90Val, "median <= p90")
		assert.LessOrEqual(t, p90Val, p95Val, "p90 <= p95")
		assert.LessOrEqual(t, p95Val, p99Val, "p95 <= p99")
	})

	t.Run("AggWithGroupBy", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | max event_properties.amount by event_type`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		for _, row := range r.Rows {
			assert.NotNil(t, row["event_type"], "should have event_type group")
			assert.NotNil(t, row["max_value"], "should have max_value metric")
		}
	})
}

func TestAdvanced_LifecycleStickiness(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("Lifecycle", func(t *testing.T) {
		r := execQuery(t, router, sk, `lifecycle page_view | last 12w | by week`)
		assert.Equal(t, "lifecycle", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
		hasStatus := false
		for _, row := range r.Rows {
			if _, ok := row["status"]; ok {
				hasStatus = true
				break
			}
		}
		assert.True(t, hasStatus, "lifecycle should include status column")
	})

	t.Run("Stickiness", func(t *testing.T) {
		r := execQuery(t, router, sk, `stickiness page_view | last 30d`)
		assert.Equal(t, "stickiness", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
		for _, row := range r.Rows {
			assert.NotNil(t, row["active_days"])
			assert.NotNil(t, row["users"])
		}
	})
}

// ---------------------------------------------------------------------------
// Test: Time Bucketing / Granularity
// ---------------------------------------------------------------------------

func TestAdvanced_TimeBucketing(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("CountByDay", func(t *testing.T) {
		r := execQuery(t, router, sk, `page_view | last 30d | count by day`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		// Each row should have a day column
		for _, row := range r.Rows {
			assert.NotNil(t, row["day"], "should have day column")
			assert.NotNil(t, row["count"], "should have count column")
		}

		// Verify total across days matches unpartitioned count
		totalByDay := float64(0)
		for _, row := range r.Rows {
			totalByDay += toFloat(row["count"])
		}
		rTotal := execQuery(t, router, sk, `page_view | last 30d | count`)
		assert.InDelta(t, countFromResult(t, &rTotal), totalByDay, 0,
			"sum of daily counts should equal total count")
	})

	t.Run("CountByWeek", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | count by week`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		for _, row := range r.Rows {
			assert.NotNil(t, row["week"], "should have week column")
		}
	})

	t.Run("CountByMonth", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 90d | count by month`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		for _, row := range r.Rows {
			assert.NotNil(t, row["month"], "should have month column")
		}
	})

	t.Run("CountByHour", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 7d | count by hour`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		for _, row := range r.Rows {
			assert.NotNil(t, row["hour"], "should have hour column")
		}
	})

	t.Run("UniqueByDay", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | unique user_id by day`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		for _, row := range r.Rows {
			assert.NotNil(t, row["day"], "should have day column")
			assert.NotNil(t, row["unique_count"], "should have unique_count column")
		}
	})

	t.Run("SumByWeek", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | sum event_properties.amount by week`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		for _, row := range r.Rows {
			assert.NotNil(t, row["week"], "should have week column")
			assert.NotNil(t, row["total"], "should have total column")
		}
	})

	t.Run("TimeBucketWithDimension", func(t *testing.T) {
		// Group by both day and browser
		r := execQuery(t, router, sk, `* | last 30d | count by day, _browser`)
		assert.Equal(t, "aggregate", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)

		for _, row := range r.Rows {
			assert.NotNil(t, row["day"], "should have day column")
			assert.NotNil(t, row["_browser"], "should have _browser column")
			assert.NotNil(t, row["count"], "should have count column")
		}
	})
}

// ---------------------------------------------------------------------------
// Test: New Operators (in, not in, contains, not contains, exists, not exists)
// ---------------------------------------------------------------------------

func TestAdvanced_Operators(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("WhereIn", func(t *testing.T) {
		// Filter to page_view and signup events
		r := execQuery(t, router, sk, `* | last 30d | where event_type in ("page_view", "signup") | count`)
		cnt := countFromResult(t, &r)

		// Cross-check: sum of individual counts
		rPV := execQuery(t, router, sk, `page_view | last 30d | count`)
		rSU := execQuery(t, router, sk, `signup | last 30d | count`)
		expected := countFromResult(t, &rPV) + countFromResult(t, &rSU)
		assert.InDelta(t, expected, cnt, 0, "in (page_view, signup) should match sum of individual counts")
	})

	t.Run("WhereInBracketList", func(t *testing.T) {
		rBracket := execQuery(t, router, sk, `* | last 30d | where event_type in ["page_view", "signup"] | count`)
		rParen := execQuery(t, router, sk, `* | last 30d | where event_type in ("page_view", "signup") | count`)
		assert.InDelta(t, countFromResult(t, &rParen), countFromResult(t, &rBracket), 0,
			"in [...] should match in (...) semantics")
	})

	t.Run("WhereNotIn", func(t *testing.T) {
		// Exclude page_view and signup
		r := execQuery(t, router, sk, `* | last 30d | where event_type not in ("page_view", "signup") | count`)
		cnt := countFromResult(t, &r)

		rAll := execQuery(t, router, sk, `* | last 30d | count`)
		rPV := execQuery(t, router, sk, `page_view | last 30d | count`)
		rSU := execQuery(t, router, sk, `signup | last 30d | count`)

		expected := countFromResult(t, &rAll) - countFromResult(t, &rPV) - countFromResult(t, &rSU)
		assert.InDelta(t, expected, cnt, 0, "not in should equal total minus included types")
	})

	t.Run("WhereNotInBracketList", func(t *testing.T) {
		rBracket := execQuery(t, router, sk, `* | last 30d | where event_type not in ["page_view", "signup"] | count`)
		rParen := execQuery(t, router, sk, `* | last 30d | where event_type not in ("page_view", "signup") | count`)
		assert.InDelta(t, countFromResult(t, &rParen), countFromResult(t, &rBracket), 0,
			"not in [...] should match not in (...) semantics")
	})

	t.Run("InPlusNotInEqualsTotal", func(t *testing.T) {
		rIn := execQuery(t, router, sk, `* | last 30d | where _browser in ("Chrome", "Firefox") | count`)
		rNotIn := execQuery(t, router, sk, `* | last 30d | where _browser not in ("Chrome", "Firefox") | count`)
		rAll := execQuery(t, router, sk, `* | last 30d | count`)

		sum := countFromResult(t, &rIn) + countFromResult(t, &rNotIn)
		assert.InDelta(t, countFromResult(t, &rAll), sum, 0, "in + not in should equal total")
	})

	t.Run("WhereContains", func(t *testing.T) {
		// Filter pages containing "/page-"
		r := execQuery(t, router, sk, `* | last 30d | where event_properties.page contains "/page-" | count`)
		cnt := countFromResult(t, &r)
		assert.Greater(t, cnt, float64(0), "should find events with pages containing /page-")
	})

	t.Run("WhereNotContains", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | where event_properties.page not contains "/page-" | count`)
		cnt := countFromResult(t, &r)
		// Events with page="/home" should be here
		assert.Greater(t, cnt, float64(0), "should find events NOT containing /page-")
	})

	t.Run("ContainsPlusNotContainsEqualsTotal", func(t *testing.T) {
		rC := execQuery(t, router, sk, `* | last 30d | where event_properties.page contains "/page-" | count`)
		rNC := execQuery(t, router, sk, `* | last 30d | where event_properties.page not contains "/page-" | count`)
		rAll := execQuery(t, router, sk, `* | last 30d | count`)

		sum := countFromResult(t, &rC) + countFromResult(t, &rNC)
		assert.InDelta(t, countFromResult(t, &rAll), sum, 0, "contains + not contains should equal total")
	})

	t.Run("WhereExists", func(t *testing.T) {
		// All events have event_properties.country set
		r := execQuery(t, router, sk, `* | last 30d | where event_properties.country exists | count`)
		rAll := execQuery(t, router, sk, `* | last 30d | count`)
		assert.InDelta(t, countFromResult(t, &rAll), countFromResult(t, &r), 0,
			"all events have country, so exists should match all")
	})

	t.Run("WhereNotExists", func(t *testing.T) {
		// No events have event_properties.nonexistent set
		r := execQuery(t, router, sk, `* | last 30d | where event_properties.nonexistent exists | count`)
		assert.InDelta(t, float64(0), countFromResult(t, &r), 0,
			"no events should have nonexistent property")
	})

	t.Run("ExistsPlusNotExistsEqualsTotal", func(t *testing.T) {
		rE := execQuery(t, router, sk, `* | last 30d | where event_properties.plan exists | count`)
		rNE := execQuery(t, router, sk, `* | last 30d | where event_properties.plan not exists | count`)
		rAll := execQuery(t, router, sk, `* | last 30d | count`)

		sum := countFromResult(t, &rE) + countFromResult(t, &rNE)
		assert.InDelta(t, countFromResult(t, &rAll), sum, 0, "exists + not exists should equal total")
	})
}

func TestAdvanced_SpecialCharacterEventSources(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	insertEventsForAdvanced(t, deps, project.ID, []eventSpec{
		{
			EventType: "checkout:started", UserID: "u-colon", DeviceID: "d-colon", SessionID: "s-colon",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.1",
			EventProps: map[string]string{"url": "https://example.com/landing"}, UserProps: map[string]string{}, Time: baseTime.Add(-5 * time.Minute),
		},
		{
			EventType: "docs.view", UserID: "u-dot", DeviceID: "d-dot", SessionID: "s-dot",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.2",
			EventProps: map[string]string{"url": "https://example.com/docs"}, UserProps: map[string]string{}, Time: baseTime.Add(-4 * time.Minute),
		},
		{
			EventType: "checkout/success", UserID: "u-slash", DeviceID: "d-slash", SessionID: "s-slash",
			Browser: "Chrome", BrowserVer: "120", OS: "macOS", OSVer: "14", DeviceType: "desktop", Platform: "web", Library: "sdk", IP: "10.0.0.3",
			EventProps: map[string]string{"url": "https://example.com/checkout/success"}, UserProps: map[string]string{}, Time: baseTime.Add(-3 * time.Minute),
		},
	})

	sk := project.SecretKey

	rColon := execQuery(t, router, sk, `checkout:started | last 1d | count`)
	assert.InDelta(t, float64(1), countFromResult(t, &rColon), 0, "unquoted colon event source should work")

	rQuoted := execQuery(t, router, sk, `"checkout:started" | last 1d | count`)
	assert.InDelta(t, float64(1), countFromResult(t, &rQuoted), 0, "quoted special-char event source should work")

	rDot := execQuery(t, router, sk, `docs.view | last 1d | count`)
	assert.InDelta(t, float64(1), countFromResult(t, &rDot), 0, "dot event source should work")

	rSlash := execQuery(t, router, sk, `checkout/success | last 1d | count`)
	assert.InDelta(t, float64(1), countFromResult(t, &rSlash), 0, "slash event source should work")
}

func TestAdvanced_CanonicalMetricSchema(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	getSingleRow := func(r queryResult) map[string]any {
		t.Helper()
		require.GreaterOrEqual(t, len(r.Rows), 1)
		return r.Rows[0]
	}

	t.Run("CountIncludesCanonicalValue", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | count`)
		row := getSingleRow(r)
		require.NotNil(t, row["count"])
		require.NotNil(t, row["value"])
		require.NotNil(t, row["metric"])
		assert.InDelta(t, toFloat(row["count"]), toFloat(row["value"]), 0)
		assert.Equal(t, "count", fmt.Sprintf("%v", row["metric"]))
	})

	t.Run("UniqueIncludesCanonicalValue", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | unique distinct_id`)
		row := getSingleRow(r)
		require.NotNil(t, row["unique_count"])
		require.NotNil(t, row["value"])
		require.NotNil(t, row["metric"])
		assert.InDelta(t, toFloat(row["unique_count"]), toFloat(row["value"]), 0)
		assert.Equal(t, "unique", fmt.Sprintf("%v", row["metric"]))
	})

	t.Run("SumIncludesCanonicalValue", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | sum event_properties.amount`)
		row := getSingleRow(r)
		require.NotNil(t, row["total"])
		require.NotNil(t, row["value"])
		require.NotNil(t, row["metric"])
		assert.InDelta(t, toFloat(row["total"]), toFloat(row["value"]), 0)
		assert.Equal(t, "sum", fmt.Sprintf("%v", row["metric"]))
	})
}

// ---------------------------------------------------------------------------
// Test: Time Shortcuts
// ---------------------------------------------------------------------------

func TestAdvanced_TimeShortcuts(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("Today", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | today | count`)
		cnt := countFromResult(t, &r)
		// Some events should be today since baseTime = now
		assert.GreaterOrEqual(t, cnt, float64(0))
	})

	t.Run("ThisWeek", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | this week | count`)
		cnt := countFromResult(t, &r)
		assert.GreaterOrEqual(t, cnt, float64(0))
	})

	t.Run("ThisMonth", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | this month | count`)
		cnt := countFromResult(t, &r)
		assert.GreaterOrEqual(t, cnt, float64(0))
	})

	t.Run("ThisYear", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | this year | count`)
		cnt := countFromResult(t, &r)
		// All events are within the last 14 days, so should be captured by this year
		rAll := execQuery(t, router, sk, `* | last 30d | count`)
		assert.InDelta(t, countFromResult(t, &rAll), cnt, 0,
			"this year should capture all events from last 14 days")
	})

	t.Run("FromTo", func(t *testing.T) {
		// Absolute date range covering all events
		from := baseTime.Add(-30 * 24 * time.Hour).Format("2006-01-02")
		to := baseTime.Add(24 * time.Hour).Format("2006-01-02")
		q := fmt.Sprintf(`* | from %s to %s | count`, from, to)
		r := execQuery(t, router, sk, q)
		cnt := countFromResult(t, &r)

		rAll := execQuery(t, router, sk, `* | last 30d | count`)
		assert.InDelta(t, countFromResult(t, &rAll), cnt, 0,
			"from-to covering all events should match last 30d")
	})
}

// ---------------------------------------------------------------------------
// Test: New Source Syntax (bare event type, wildcard, leading pipe)
// ---------------------------------------------------------------------------

func TestAdvanced_SourceSyntax(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("BareEventType", func(t *testing.T) {
		r := execQuery(t, router, sk, `signup | last 30d | count`)
		cnt := countFromResult(t, &r)
		assert.InDelta(t, float64(4), cnt, 0, "should have 4 signup events")
	})

	t.Run("WildcardStar", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | count`)
		cnt := countFromResult(t, &r)
		assert.Greater(t, cnt, float64(0))
	})

	t.Run("LeadingPipe", func(t *testing.T) {
		r := execQuery(t, router, sk, `| last 30d | count`)
		cnt := countFromResult(t, &r)

		rStar := execQuery(t, router, sk, `* | last 30d | count`)
		assert.InDelta(t, countFromResult(t, &rStar), cnt, 0,
			"leading pipe should be equivalent to wildcard")
	})

	t.Run("WhereWithDottedField", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | where event_properties.country = "US" | last 30d | count`)
		cnt := countFromResult(t, &r)
		// All events have country=US in our dataset
		rAll := execQuery(t, router, sk, `* | last 30d | count`)
		assert.InDelta(t, countFromResult(t, &rAll), cnt, 0,
			"all events have country=US so dotted field filter should match all")
	})

	t.Run("EventTypeWithDottedWhereFilter", func(t *testing.T) {
		r := execQuery(t, router, sk, `page_view | where event_properties.plan = "free" | last 30d | count`)
		cnt := countFromResult(t, &r)
		assert.Greater(t, cnt, float64(0))
	})
}

// ---------------------------------------------------------------------------
// Test: Error cases for new query types
// ---------------------------------------------------------------------------

func TestAdvanced_Errors(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App
	sk := project.SecretKey

	t.Run("FunnelTooFewSteps", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `funnel signup | last 30d`)
	})

	t.Run("PathsMissingDirection", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `paths signup | last 30d`)
	})

	t.Run("UserMissingID", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `user | last 30d`)
	})

	t.Run("FormulaBadFunction", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `formula badFunc(signup) | last 30d`)
	})

	t.Run("UnknownFieldInWhere", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `* | last 30d | where totally_bogus_field = "x" | count`)
	})

	t.Run("SumWithoutField", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `* | last 30d | sum`)
	})

	t.Run("AvgWithoutField", func(t *testing.T) {
		execQueryExpectError(t, router, sk, `* | last 30d | avg`)
	})
}

// ---------------------------------------------------------------------------
// Test: Limit and Sort stages
// ---------------------------------------------------------------------------

func TestAdvanced_LimitSort(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("LimitInQuery", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | count by event_type | limit 2`)
		assert.LessOrEqual(t, len(r.Rows), 2, "limit 2 should return at most 2 rows")
	})

	t.Run("TopSyntax", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | count by _browser | top 1`)
		assert.Len(t, r.Rows, 1, "top 1 should return exactly 1 row")
	})

	t.Run("SortAsc", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | count by event_type | sort count asc`)
		require.GreaterOrEqual(t, len(r.Rows), 2)

		for i := 1; i < len(r.Rows); i++ {
			prev := toFloat(r.Rows[i-1]["count"])
			curr := toFloat(r.Rows[i]["count"])
			assert.LessOrEqual(t, prev, curr, "sort asc: row %d count should be <= row %d count", i-1, i)
		}
	})

	t.Run("SortDesc", func(t *testing.T) {
		r := execQuery(t, router, sk, `* | last 30d | count by event_type | sort count desc`)
		require.GreaterOrEqual(t, len(r.Rows), 2)

		for i := 1; i < len(r.Rows); i++ {
			prev := toFloat(r.Rows[i-1]["count"])
			curr := toFloat(r.Rows[i]["count"])
			assert.GreaterOrEqual(t, prev, curr, "sort desc: row %d count should be >= row %d count", i-1, i)
		}
	})

	t.Run("Lists", func(t *testing.T) {
		column := func(q, name string) []string {
			rows := execQuery(t, router, sk, q).Rows
			values := make([]string, 0, len(rows))
			for _, row := range rows {
				values = append(values, fmt.Sprint(row[name]))
			}
			return values
		}
		for i, amount := range []string{"9", "100", "20", ""} {
			props := map[string]string{}
			if amount != "" {
				props["amount"] = amount
			}
			track(t, router, sk, string(mustJSON(t, map[string]any{
				"event_type": "sorted", "user_id": "sorter", "event_properties": props, "time": baseTime.Add(-time.Duration(i) * time.Minute),
			})))
		}
		require.NoError(t, deps.Buffer.Flush(t.Context()))
		oldest := column(`sorted | list | sort time asc`, "time")
		assert.Len(t, oldest, 4)
		assert.IsIncreasing(t, oldest)
		for _, source := range []string{"sorted", `user "sorter"`} {
			assert.Equal(t, []string{"map[amount:100]", "map[amount:20]", "map[amount:9]", "map[]"},
				column(source+` | where event_type = "sorted" | list | sort event_properties.amount desc`, "event_properties"),
				"numbers are sorted as numbers, and what has none is last")
		}
		assert.IsNonDecreasing(t, column(`users | list | sort user_id asc`, "user_id"))
		assert.IsNonIncreasing(t, column(`users | list | sort user_id desc`, "user_id"))
	})

	t.Run("SortByWhatTheAnswerDoesNotHave", func(t *testing.T) {
		for _, q := range []string{
			`signup | last 7d | sort time asc`,
			`users | sort user_id desc`,
			`signup | count by day | sort event_type`,
			`sessions | count | sort session.duration`,
		} {
			rec := query(t, router, sk, q, "json")
			assert.Equal(t, http.StatusBadRequest, rec.Code, q)
			assert.Contains(t, rec.Body.String(), "can be sorted by", q)
		}
		for _, q := range []string{
			`signup | last 7d | count by day, _os | sort _os`,
			`signup | last 7d | count by day | sort day desc`,
			`users | count by user.plan | sort user.plan`,
			`sessions | sort avg_duration`,
		} {
			execQuery(t, router, sk, q)
		}
	})

	t.Run("UserPropertiesHaveAName", func(t *testing.T) {
		assert.Equal(t, []string{"user_plan", "count"}, execQuery(t, router, sk, `users | count by user.plan`).Columns)
	})

	t.Run("LimitViaRequestBody", func(t *testing.T) {
		body := mustJSON(t, map[string]any{
			"q":      `* | last 30d | list`,
			"format": "json",
			"limit":  3,
		})
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/query", bytes.NewReader(body))
		req.Header.Set("X-Api-Key", sk)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var r queryResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &r))
		assert.Len(t, r.Rows, 3, "request body limit=3 should return 3 rows")
	})
}

// ---------------------------------------------------------------------------
// Test: Cross-query consistency
// ---------------------------------------------------------------------------

func TestAdvanced_CrossQueryConsistency(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("ListCountConsistency", func(t *testing.T) {
		rCount := execQuery(t, router, sk, `signup | last 30d | count`)
		rList := execQuery(t, router, sk, `signup | last 30d | list`)
		assert.InDelta(t, countFromResult(t, &rCount), float64(len(rList.Rows)), 0,
			"count should match list row count")
	})

	t.Run("GroupBySumsToTotal", func(t *testing.T) {
		rTotal := execQuery(t, router, sk, `* | last 30d | count`)
		rByType := execQuery(t, router, sk, `* | last 30d | count by event_type`)

		groupSum := float64(0)
		for _, row := range rByType.Rows {
			groupSum += toFloat(row["count"])
		}
		assert.InDelta(t, countFromResult(t, &rTotal), groupSum, 0,
			"group by counts should sum to total")
	})

	t.Run("UniqueNeverExceedsCount", func(t *testing.T) {
		rCount := execQuery(t, router, sk, `page_view | last 30d | count`)
		rUnique := execQuery(t, router, sk, `page_view | last 30d | unique user_id`)
		assert.LessOrEqual(t, uniqueFromResult(t, &rUnique), countFromResult(t, &rCount),
			"unique users should never exceed total event count")
	})

	t.Run("AvgEqualsCountDivSum", func(t *testing.T) {
		rSum := execQuery(t, router, sk, `* | last 30d | sum event_properties.amount`)
		rAvg := execQuery(t, router, sk, `* | last 30d | avg event_properties.amount`)
		rCount := execQuery(t, router, sk, `* | last 30d | count`)

		s := toFloat(rSum.Rows[0]["total"])
		a := toFloat(rAvg.Rows[0]["average"])
		c := countFromResult(t, &rCount)

		computed := s / c
		assert.InDelta(t, a, computed, 0.1, "avg should equal sum/count")
	})

	t.Run("BareEventMatchesWhereFilter", func(t *testing.T) {
		rBare := execQuery(t, router, sk, `purchase | last 30d | count`)
		rWhere := execQuery(t, router, sk, `* | where event_type = "purchase" | last 30d | count`)
		assert.InDelta(t, countFromResult(t, &rBare), countFromResult(t, &rWhere), 0,
			"bare event type should match where filter on event_type")
	})
}

// ---------------------------------------------------------------------------
// Test: Inspect
// ---------------------------------------------------------------------------

func TestAdvanced_Inspect(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	router := deps.App

	baseTime := time.Now().UTC()
	dataset := buildAdvancedDataset(baseTime)
	insertEventsForAdvanced(t, deps, project.ID, dataset)
	sk := project.SecretKey

	t.Run("InspectAll", func(t *testing.T) {
		r := execQuery(t, router, sk, `inspect * | last 30d`)
		assert.Equal(t, "inspect", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 2, "should have multiple event types")

		// Check expected columns.
		assert.Contains(t, r.Columns, "event_type")
		assert.Contains(t, r.Columns, "count")
		assert.Contains(t, r.Columns, "unique_users")

		// All four journey event types should be present.
		eventTypes := map[string]bool{}
		for _, row := range r.Rows {
			et := fmt.Sprintf("%v", row["event_type"])
			eventTypes[et] = true
		}
		assert.True(t, eventTypes["page_view"], "should include page_view")
		assert.True(t, eventTypes["signup"], "should include signup")
		assert.True(t, eventTypes["purchase"], "should include purchase")
	})

	t.Run("InspectAllNoArg", func(t *testing.T) {
		// "inspect" without * should also work as inspect-all.
		r := execQuery(t, router, sk, `inspect | last 30d`)
		assert.Equal(t, "inspect", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 2, "should have multiple event types")
	})

	t.Run("InspectSingleEvent", func(t *testing.T) {
		r := execQuery(t, router, sk, `inspect purchase | last 30d`)
		assert.Equal(t, "inspect", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1, "should have at least summary row")

		// Find the summary row.
		var summaryRow map[string]any
		for _, row := range r.Rows {
			if fmt.Sprintf("%v", row["section"]) == "summary" {
				summaryRow = row
				break
			}
		}
		require.NotNil(t, summaryRow, "should have a summary row")
		assert.NotEmpty(t, fmt.Sprintf("%v", summaryRow["total_events"]), "summary should have total_events")
		assert.NotEmpty(t, fmt.Sprintf("%v", summaryRow["unique_users"]), "summary should have unique_users")

		// Check property rows exist (the advanced dataset sets event_properties on events).
		propCount := 0
		for _, row := range r.Rows {
			if fmt.Sprintf("%v", row["section"]) == "property" {
				propCount++
				// Each property row should have coverage and top_values.
				assert.Contains(t, r.Columns, "coverage")
				assert.Contains(t, r.Columns, "top_values")
				assert.Contains(t, r.Columns, "inferred_type")
			}
		}
		assert.GreaterOrEqual(t, propCount, 1, "purchase events have event_properties, so properties should be found")
	})

	t.Run("InspectSingleEventDefaultTimeRange", func(t *testing.T) {
		// Without explicit time range, defaults to 7d. Test dataset spans 14 days,
		// so use page_view which has events in the recent 7 days.
		r := execQuery(t, router, sk, `inspect page_view`)
		assert.Equal(t, "inspect", r.Mode)
		require.GreaterOrEqual(t, len(r.Rows), 1)
	})

	t.Run("InspectLLMFormat", func(t *testing.T) {
		// Test LLM (Markdown) output format.
		body, err := json.Marshal(map[string]string{"q": "inspect purchase | last 30d", "format": "llm"})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/query", bytes.NewReader(body))
		req.Header.Set("X-Api-Key", sk)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "query should succeed: %s", w.Body.String())

		md := w.Body.String()
		assert.Contains(t, md, "Inspect")
		assert.Contains(t, md, "Summary")
	})
}
