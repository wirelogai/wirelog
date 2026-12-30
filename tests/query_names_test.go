package tests

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Visitors choose the names of properties. Grouping by one that is named like a
// column, or like a name inside the compiled SQL, must count the same events as
// grouping by any other.
func TestPropertyNamesDoNotChangeAnswers(t *testing.T) {
	names := strings.Fields("event_type event_properties time distinct_id mapped_user_id null count unique_count value metric users level evts t1 cohort_week day user_id status " +
		"project_id device_id session_id event_code active_periods _wl_step _wl_periods periods dup_keys")
	if all := os.Getenv("NAMES"); all != "" {
		names = strings.Fields(all)
	}
	forEachMemorySize(t, func(t *testing.T, deps *testDeps) {
		t.Helper()
		checkPropertyNames(t, deps, names)
	})
}

func checkPropertyNames(t *testing.T, deps *testDeps, names []string) {
	t.Helper()
	project := createTestProject(t, deps, "property names")
	setPolicy(t, deps, project.ID, `{"queries_per_minute": 10000, "queries_per_hour": 100000}`)
	now := time.Now().UTC().Truncate(time.Second)
	types := []string{"signup", "purchase", "signup", "purchase", "signup", "visit"}
	events := make([]eventSpec, 0, len(types))
	for i, event := range types {
		value := []string{"a", "b"}[i/2%2]
		props := map[string]string{"neutral": value}
		for _, name := range names {
			props[name] = value
		}
		events = append(events, eventSpec{
			EventType: event, UserID: fmt.Sprintf("u%d", i/2), DeviceID: fmt.Sprintf("d%d", i/2), SessionID: fmt.Sprintf("s%d", i/2),
			EventProps: props, Time: now.Add(time.Duration(i-60) * time.Minute),
		})
	}
	insertEvents(t, deps, project.ID, events)

	// answer holds each row's values, without the names of their columns.
	answer := func(t *testing.T, q string) []string {
		t.Helper()
		rec := query(t, deps, project.SecretKey, q, "json")
		if rec.Code != http.StatusOK {
			return []string{rec.Body.String()}
		}
		result := decodeBody[queryResult](t, rec, http.StatusOK)
		rows := []string{fmt.Sprint(len(result.Columns), " columns")}
		for _, row := range result.Rows {
			delete(row, "metric") // the answer's own fields, which repeat the count
			delete(row, "value")
			values := slices.SortedFunc(maps.Values(row), func(a, b any) int { return cmp.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
			rows = append(rows, fmt.Sprint(values))
		}
		slices.Sort(rows)
		return rows
	}
	for _, q := range []string{
		"signup | last 1d | count by event_properties.%s",
		"* | last 1d | unique distinct_id by day, event_properties.%s",
		"signup | last 1d | latest event_properties.%s | count by last_value",
		"funnel signup -> purchase | last 1d | by event_properties.%s",
		"retention signup | last 1d | by event_properties.%s",
		"paths from signup | last 1d | by event_properties.%s",
		`user "u1" | last 1d | count by event_properties.%s`,
	} {
		want := answer(t, fmt.Sprintf(q, "neutral"))
		t.Log(q, want)
		for _, name := range names {
			assert.Equal(t, want, answer(t, fmt.Sprintf(q, name)), "NAME %s IN %s", name, q)
		}
	}
}
