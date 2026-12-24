package tests

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/service"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type usageBody struct {
	EventsStored   *int64 `json:"events_stored"`
	Date           string `json:"date"`
	EventsIngested int64  `json:"events_ingested"`
	QueriesRun     int64  `json:"queries_run"`
}

func TestUsage_CountsFlushedEventsAndQueries(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	for range 2 {
		requireStatus(t, track(t, deps, project.PublicKey, `{"events":[{"event_type":"a"},{"event_type":"b"},{"event_type":"c"}]}`), http.StatusOK)
		requireStatus(t, track(t, deps, other.PublicKey, pageViewBody), http.StatusOK)
		require.NoError(t, deps.Buffer.Flush(t.Context()))
	}
	for range 5 {
		requireStatus(t, query(t, deps, project.SecretKey, "* | count", "json"), http.StatusOK)
	}

	for name, api := range projectAPIs(t, deps) {
		t.Run(name, func(t *testing.T) {
			require.EventuallyWithT(t, func(c *assert.CollectT) { // queries are counted after they answer
				usage := decodeBody[[]usageBody](t, send(t, deps, http.MethodGet, api.path+"/"+project.ID+"/usage", "", api.auth), http.StatusOK)
				if assert.Len(c, usage, 1) {
					assert.Equal(c, time.Now().UTC().Format(time.DateOnly), usage[0].Date)
					assert.Equal(c, int64(6), usage[0].EventsIngested)
					assert.Equal(c, int64(5), usage[0].QueriesRun)
					assert.NotNil(c, usage[0].EventsStored, "released CLIs read this field")
				}
			}, 5*time.Second, 20*time.Millisecond)
		})
	}
}

func TestUsage_DateRange(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	path := "/api/projects/" + project.ID + "/usage"
	assert.Equal(t, "[]\n", send(t, deps, http.MethodGet, path, "", deps.asAdmin).Body.String())

	_, err := deps.DB.ExecContext(t.Context(), `
		INSERT INTO usage_daily (project_id, date, events_ingested) VALUES
		($1, '2026-02-15', 1000), ($1, '2026-02-16', 2000), ($1, '2026-02-17', 3000), ($1, '2026-02-18', 4000)
	`, project.ID)
	require.NoError(t, err)
	usage := decodeBody[[]usageBody](t, send(t, deps, http.MethodGet, path+"?from=2026-02-16&to=2026-02-17", "", deps.asAdmin), http.StatusOK)
	require.Len(t, usage, 2)
	assert.Equal(t, "2026-02-16", usage[0].Date)
	assert.Equal(t, int64(2000), usage[0].EventsIngested)
	assert.Equal(t, "2026-02-17", usage[1].Date)
	assert.Equal(t, int64(3000), usage[1].EventsIngested)

	for _, params := range []string{"?from=yesterday", "?to=2026-13-01"} {
		requireStatus(t, send(t, deps, http.MethodGet, path+params, "", deps.asAdmin), http.StatusBadRequest)
	}
}

func TestQueryRateLimit(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	setPolicy(t, deps, "", `{"queries_per_minute": 2}`)
	for range 2 {
		requireStatus(t, query(t, deps, project.SecretKey, "* | count", "json"), http.StatusOK)
	}
	limited := query(t, deps, project.SecretKey, "* | count", "json")
	requireStatus(t, limited, http.StatusTooManyRequests)
	assert.NotEmpty(t, limited.Header().Get("Retry-After"))
	requireStatus(t, query(t, deps, other.SecretKey, "* | count", "json"), http.StatusOK)

	// A program cannot use up what the administrator may ask, who has the same limit.
	fromUI := func() *httptest.ResponseRecorder {
		return send(t, deps, http.MethodPost, "/api/projects/"+project.ID+"/query", `{"q":"* | count","format":"json"}`, deps.asAdmin)
	}
	requireStatus(t, fromUI(), http.StatusOK)
	requireStatus(t, fromUI(), http.StatusOK)
	requireStatus(t, fromUI(), http.StatusTooManyRequests)
}

// Like every other rate limit.
func TestQueryRateLimit_ZeroRefusesEverything(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	for _, limit := range []string{"queries_per_minute", "queries_per_hour"} {
		setPolicy(t, deps, "", `{"`+limit+`": 0}`)
		requireStatus(t, query(t, deps, project.SecretKey, "* | count", "json"), http.StatusTooManyRequests)
	}
}

func TestRetentionSweep(t *testing.T) {
	deps := setupDeps(t)
	ctx := t.Context()
	limited := createTestProject(t, deps, "Instance-wide limit")
	longer := createTestProject(t, deps, "Longer limit")
	unlimited := createTestProject(t, deps, "No limit")
	setPolicy(t, deps, "", `{"retention_days": 1}`)
	setPolicy(t, deps, longer.ID, `{"retention_days": 365}`)
	setPolicy(t, deps, unlimited.ID, `{"retention_days": 0}`)

	projects := []*testProject{limited, longer, unlimited}
	old := time.Now().UTC().AddDate(0, 0, -30)
	for _, p := range projects {
		storeEvents(t, deps,
			service.EnrichedEvent{ProjectID: p.ID, InsertID: uuid.NewString(), EventType: "old", UserID: "u1", SessionID: "old", Time: old},
			service.EnrichedEvent{ProjectID: p.ID, InsertID: uuid.NewString(), EventType: "new", UserID: "u1", SessionID: "new"},
		)
		insertTestChoiceExposure(t, deps, p.ID, "old", "u1", old)
		insertTestChoiceExposure(t, deps, p.ID, "new", "u1", time.Now())
		requireStored(t, deps, p.ID, 2, "events", "events_by_user", "sessions_agg", "choice_exposures")
	}

	deps.Retention.Sweep(ctx)

	for i, want := range []uint64{1, 2, 2} {
		requireStored(t, deps, projects[i].ID, want, "events", "events_by_user", "sessions_agg", "choice_exposures")
	}
}

// Many events do not renew the profile, so an old one may belong to someone who is active.
func TestRetentionSweep_KeepsProfilesInUse(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	setPolicy(t, deps, project.ID, `{"retention_days": 7}`)
	old := time.Now().UTC().AddDate(0, 0, -30)
	for _, user := range []string{"active", "anonymous", "gone"} {
		err := deps.CH.Exec(t.Context(), `INSERT INTO device_user_map (project_id, device_id, user_id, updated_at)
			VALUES ({projectID:UUID}, {device:String}, {user:String}, now64(3) - INTERVAL 30 DAY)`,
			db.Param("projectID", project.ID), db.Param("device", user+"-device"), db.Param("user", user))
		require.NoError(t, err)
		err = deps.CH.Exec(t.Context(), `INSERT INTO user_profiles (project_id, user_id, email, updated_at)
			VALUES ({projectID:UUID}, {user:String}, 'a@example.com', now64(3) - INTERVAL 30 DAY)`,
			db.Param("projectID", project.ID), db.Param("user", user))
		require.NoError(t, err)
	}
	storeEvents(t, deps,
		service.EnrichedEvent{ProjectID: project.ID, InsertID: uuid.NewString(), EventType: "new", UserID: "active"},
		service.EnrichedEvent{ProjectID: project.ID, InsertID: uuid.NewString(), EventType: "new", DeviceID: "anonymous-device"},
		service.EnrichedEvent{ProjectID: project.ID, InsertID: uuid.NewString(), EventType: "old", UserID: "gone", Time: old},
		service.EnrichedEvent{ProjectID: project.ID, InsertID: uuid.NewString(), EventType: "old", DeviceID: "gone-device", Time: old},
		// The same names in another project count for nothing.
		service.EnrichedEvent{ProjectID: other.ID, InsertID: uuid.NewString(), EventType: "new", UserID: "gone", DeviceID: "gone-device"},
	)

	deps.Retention.Sweep(t.Context())

	for user, want := range map[string]struct{ links, profiles uint64 }{"active": {0, 1}, "anonymous": {1, 1}, "gone": {0, 0}} {
		requireUserStored(t, deps, project.ID, user, want.links, "device_user_map")
		requireUserStored(t, deps, project.ID, user, want.profiles, "user_profiles")
	}
}
