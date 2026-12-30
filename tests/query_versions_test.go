package tests

import (
	"net/http"
	"testing"
	"time"

	"wirelog/internal/config"
	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forEachMemorySize runs a test with the queries of a large and of a small server.
func forEachMemorySize(t *testing.T, test func(t *testing.T, deps *testDeps)) {
	t.Helper()
	for name, megabytes := range map[string]int{"small": 512, "large": 2048} {
		t.Run(name, func(t *testing.T) {
			test(t, setupDeps(t, func(c *config.Config) { c.ClickHouseMemoryMB = megabytes }))
		})
	}
}

// An event that is sent again replaces the first one, also when it names another
// user or device. The first one must not show up as anybody's.
func TestResentEventBelongsToWhomItNamesLast(t *testing.T) {
	forEachMemorySize(t, func(t *testing.T, deps *testDeps) {
		t.Helper()
		project := createTestProject(t, deps, "resent")
		require.Equal(t, http.StatusOK, identify(t, deps, project.SecretKey, `{"user_id":"owner","device_id":"first"}`))
		at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
		event := func(id, user, device string) service.EnrichedEvent {
			return service.EnrichedEvent{ProjectID: project.ID, InsertID: id, EventType: "change", UserID: user, DeviceID: device, Time: at}
		}
		storeEvents(t, deps, event("a", "alice", ""), event("b", "", "first"))
		time.Sleep(5 * time.Millisecond) // versions are told apart by when they were stored
		storeEvents(t, deps, event("a", "bob", ""), event("b", "", "second"))

		for user, want := range map[string]int{"alice": 0, "bob": 1, "owner": 0, "first": 0, "second": 1} {
			counted := execQuery(t, deps, project.SecretKey, `user "`+user+`" | count`)
			assert.InDelta(t, want, countFromResult(t, &counted), 0, user)
			for _, q := range []string{`user "` + user + `"`, `user "` + user + `" | where event_type = "change" | sort time asc`} {
				assert.Len(t, execQuery(t, deps, project.SecretKey, q).Rows, want, q)
			}
		}
		export := send(t, deps, http.MethodGet, "/api/gdpr/users/owner/export", "", withKey(project.SecretKey))
		require.Equal(t, http.StatusOK, export.Code)
		assert.NotContains(t, export.Body.String(), `"change"`, "the event is another device's now")
	})
}

// A group by a field of the session is about events that have a session.
func TestRetentionBySessionNeedsASession(t *testing.T) {
	forEachMemorySize(t, func(t *testing.T, deps *testDeps) {
		t.Helper()
		project := createTestProject(t, deps, "sessions")
		now := time.Now().UTC()
		event := func(id, user, session, kind string, days int) service.EnrichedEvent {
			return service.EnrichedEvent{ProjectID: project.ID, InsertID: id, EventType: kind, UserID: user, SessionID: session, Time: now.Add(-time.Duration(days)*24*time.Hour - time.Minute)}
		}
		storeEvents(t, deps,
			event("1", "without", "s1", "signup", 1), event("2", "without", "", "purchase", 0),
			event("3", "with", "s2", "signup", 1), event("4", "with", "s3", "purchase", 0))
		for _, q := range []string{
			"retention signup returning purchase | by day, session.first_event",
			"retention signup | by day, session.first_event",
		} {
			rows := execQuery(t, deps, project.SecretKey, q).Rows
			require.Len(t, rows, 1, q)
			assert.InDelta(t, 1, rows[0]["day_1"], 0, q)
		}
	})
}
