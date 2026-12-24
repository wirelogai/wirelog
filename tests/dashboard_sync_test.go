package tests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testDashboardYAML = `version: 1
id: focus
title: Focus Dashboard
sections:
  - title: Activity
    cards:
      - id: active-users
        title: Active Users
        kind: chart
        viz: line
        query: active | last 30d | unique distinct_id by day
`

func TestDashboardSync_VersionsAndIsolation(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Dashboard Project"), createTestProject(t, deps, "Other")
	token := createTestToken(t, deps, project, "query", "dashboards")

	// Released CLIs still ask for personal dashboards; every dashboard belongs to its project.
	created := syncDashboard(t, deps, token, "focus", testDashboardYAML, "personal", http.StatusOK)
	assert.True(t, created.Changed)
	assert.False(t, created.MetadataChanged)
	assert.Equal(t, 1, created.Dashboard.Version)
	assert.Equal(t, "project", created.Dashboard.Visibility)
	assert.Equal(t, project.ID, created.Dashboard.ProjectID)

	for _, visibility := range []string{"personal", "project", ""} {
		unchanged := syncDashboard(t, deps, project.SecretKey, "focus", testDashboardYAML, visibility, http.StatusOK)
		assert.False(t, unchanged.Changed)
		assert.False(t, unchanged.MetadataChanged)
		assert.Equal(t, created.Dashboard, unchanged.Dashboard)
	}
	syncDashboard(t, deps, token, "focus", testDashboardYAML, "everyone", http.StatusBadRequest)

	updatedYAML := strings.Replace(testDashboardYAML, "Focus Dashboard", "Focus Dashboard Updated", 1)
	updated := syncDashboard(t, deps, token, "focus", updatedYAML, "", http.StatusOK)
	assert.True(t, updated.Changed)
	assert.Equal(t, 2, updated.Dashboard.Version)
	assert.Equal(t, created.Dashboard.ID, updated.Dashboard.ID)

	otherSync := syncDashboard(t, deps, other.SecretKey, "focus", testDashboardYAML, "", http.StatusOK)
	assert.NotEqual(t, updated.Dashboard.ID, otherSync.Dashboard.ID)
	assert.Equal(t, 1, otherSync.Dashboard.Version)

	path := "/api/projects/" + project.ID + "/dashboards"
	list := send(t, deps, http.MethodGet, path, "", deps.asAdmin)
	assert.NotContains(t, list.Body.String(), `"config"`)
	assert.Equal(t, []dashboardItem{updated.Dashboard}, decodeBody[[]dashboardItem](t, list, http.StatusOK))
	got := send(t, deps, http.MethodGet, path+"/"+updated.Dashboard.ID, "", deps.asAdmin)
	assert.Equal(t, updated.Dashboard, decodeBody[dashboardItem](t, got, http.StatusOK))
	assert.Contains(t, got.Body.String(), "Focus Dashboard Updated")
	requireStatus(t, send(t, deps, http.MethodGet, path+"/"+otherSync.Dashboard.ID, "", deps.asAdmin), http.StatusNotFound)
	requireStatus(t, send(t, deps, http.MethodGet, path+"/not-a-uuid", "", deps.asAdmin), http.StatusNotFound)
	requireStatus(t, send(t, deps, http.MethodGet, path, ""), http.StatusUnauthorized)
}

func TestDashboardSync_Rejects(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	for name, source := range map[string]string{
		"unknown-field": strings.Replace(testDashboardYAML, "title: Focus Dashboard", "project_id: 00000000-0000-0000-0000-000000000000\ntitle: Focus Dashboard", 1),
		"invalid-query": strings.Replace(testDashboardYAML, "active | last 30d | unique distinct_id by day", "active | definitely_not_a_stage", 1),
		"secret":        strings.Replace(testDashboardYAML, "title: Focus Dashboard", "title: \"\\x73k_"+strings.Repeat("0a", 16)+`"`, 1),
		"anchors":       strings.Replace(testDashboardYAML, "title: Focus Dashboard", "title: &title Focus Dashboard", 1),
	} {
		t.Run(name, func(t *testing.T) {
			// The key must match the document, so that is not why it is rejected.
			syncDashboard(t, deps, project.SecretKey, "focus", source, "project", http.StatusBadRequest)
		})
	}
	syncDashboard(t, deps, project.SecretKey, "oversized", strings.Repeat("x", (1<<20)+1), "project", http.StatusRequestEntityTooLarge)
}

// A few names for one long text could stand for gigabytes.
func TestDashboardSync_StoresNoMoreThanItReceives(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Amplified")
	var options, variables strings.Builder
	options.WriteString("{label: &s " + strings.Repeat("A", 250) + ", value: v0, fragment: *s}")
	for i := 1; i < 200; i++ {
		fmt.Fprintf(&options, ", {label: *s, value: v%d, fragment: *s}", i)
	}
	source := testDashboardYAML + "variables:\n  a: {type: select, default: v0, options: &o [" + options.String() + "]}\n"
	for i := range 20 {
		fmt.Fprintf(&variables, "  b%d: {type: select, default: v0, options: *o}\n", i)
	}
	body := string(mustJSON(t, map[string]string{"source_yaml": source + variables.String()}))
	rec := send(t, deps, http.MethodPut, "/api/dashboard-sync/focus", body, withKey(project.SecretKey))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Less(t, rec.Body.Len(), len(body))
}

func TestDashboardSync_BoundsAProject(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Full"), createTestProject(t, deps, "Other")
	database := deps.DB
	dashboards := service.NewDashboardService(database)
	sync := func(projectID, key string, size, change int) error {
		_, err := dashboards.Sync(t.Context(), &service.SyncDashboardCommand{
			ProjectID: projectID, Key: key,
			SourceYAML: strings.Replace(testDashboardYAML, "id: focus\ntitle: Focus", fmt.Sprintf("title: Focus %d", change), 1) + "# " + strings.Repeat("x", size),
		})
		return err
	}
	stored := func(projectID string) (size, versions int) {
		require.NoError(t, database.QueryRowContext(t.Context(), `
			SELECT coalesce(sum(octet_length(source_yaml) + octet_length(config_json)), 0), count(*)
			FROM dashboard_versions v JOIN dashboards d ON d.id = v.dashboard_id WHERE d.project_id = $1
		`, projectID).Scan(&size, &versions))
		return size, versions
	}
	const limit = 10 << 20

	// Earlier versions make room, oldest first, and only in the same project.
	require.NoError(t, sync(other.ID, "focus", 1<<19, 0))
	require.NoError(t, sync(project.ID, "small", 0, 0))
	for change := range 25 {
		require.NoError(t, sync(project.ID, "large", 1<<19, change))
	}
	size, versions := stored(project.ID)
	assert.LessOrEqual(t, size, limit)
	assert.Equal(t, 20, versions)
	_, versions = stored(other.ID)
	assert.Equal(t, 1, versions)

	// Current versions are never removed to make room.
	for i := range 18 {
		require.NoError(t, sync(project.ID, fmt.Sprint("large-", i), 1<<19, 0))
	}
	require.ErrorIs(t, sync(project.ID, "one-too-many", 1<<20, 0), service.ErrDashboardLimit)
	list, err := dashboards.List(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Len(t, list, 20)

	// The number of dashboards is limited too, but not changes to them.
	for i := range 99 {
		require.NoError(t, sync(other.ID, fmt.Sprint("more-", i), 0, 0))
	}
	require.ErrorIs(t, sync(other.ID, "one-too-many", 0, 0), service.ErrDashboardLimit)
	require.NoError(t, sync(other.ID, "more-1", 0, 1))
	syncDashboard(t, deps, other.SecretKey, "one-too-many", strings.Replace(testDashboardYAML, "id: focus\n", "", 1), "", http.StatusForbidden)
}

func TestDashboardSync_Delete(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Mine"), createTestProject(t, deps, "Other")
	for _, p := range []*testProject{project, other} {
		syncDashboard(t, deps, p.SecretKey, "focus", testDashboardYAML, "", http.StatusOK)
	}
	remove := func(key string) int {
		return send(t, deps, http.MethodDelete, "/api/dashboard-sync/focus", "", withKey(key)).Code
	}
	assert.Equal(t, http.StatusForbidden, remove(project.PublicKey))
	assert.Equal(t, http.StatusForbidden, remove(createTestToken(t, deps, project, "query")))
	assert.Equal(t, http.StatusNoContent, remove(createTestToken(t, deps, project, "dashboards")))
	assert.Equal(t, http.StatusNotFound, remove(project.SecretKey))

	list := send(t, deps, http.MethodGet, "/api/projects/"+other.ID+"/dashboards", "", deps.asAdmin)
	assert.Len(t, decodeBody[[]dashboardItem](t, list, http.StatusOK), 1)
	// A dashboard with the same key starts again.
	assert.Equal(t, 1, syncDashboard(t, deps, project.SecretKey, "focus", testDashboardYAML, "", http.StatusOK).Dashboard.Version)
}

func TestDashboardSync_Limited(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Busy")
	var limited *httptest.ResponseRecorder
	for range 130 { // 60 a minute, and a minute may end meanwhile
		limited = send(t, deps, http.MethodDelete, "/api/dashboard-sync/none", "", withKey(project.SecretKey))
		if limited.Code == http.StatusTooManyRequests {
			break
		}
	}
	requireStatus(t, limited, http.StatusTooManyRequests)
	wait, err := strconv.Atoi(limited.Header().Get("Retry-After"))
	require.NoError(t, err)
	left := 60 - time.Now().Second() // until the minute ends, when the limit starts again
	assert.InDelta(t, left, wait, 2)
}

type dashboardItem struct {
	ID         string `json:"id"`
	ProjectID  string `json:"project_id"`
	Visibility string `json:"visibility"`
	Version    int    `json:"version"`
}

type dashboardSyncResponse struct {
	Dashboard       dashboardItem `json:"dashboard"`
	Changed         bool          `json:"changed"`
	MetadataChanged bool          `json:"metadata_changed"`
}

func syncDashboard(t *testing.T, h http.Handler, key, dashboardKey, sourceYAML, visibility string, wantStatus int) dashboardSyncResponse {
	t.Helper()
	body := string(mustJSON(t, map[string]string{"source_yaml": sourceYAML, "visibility": visibility}))
	rec := send(t, h, http.MethodPut, "/api/dashboard-sync/"+dashboardKey, body, withKey(key))
	if wantStatus != http.StatusOK {
		requireStatus(t, rec, wantStatus)
		return dashboardSyncResponse{}
	}
	return decodeBody[dashboardSyncResponse](t, rec, http.StatusOK)
}
