package tests

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"wirelog/internal/app"
	"wirelog/internal/config"
	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inParallel runs f n times at once.
func inParallel(n int, f func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			f(i)
		})
	}
	close(start)
	wg.Wait()
}

func TestParallelDashboardSyncs(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	dashboards := service.NewDashboardService(deps.DB)
	syncBoard := func(key, source string) (*service.DashboardSyncResult, error) {
		return dashboards.Sync(t.Context(), &service.SyncDashboardCommand{ProjectID: project.ID, Key: key, SourceYAML: source})
	}
	const n = 20

	// The same change at once makes one version.
	changed := make([]bool, n)
	inParallel(n, func(i int) {
		result, err := syncBoard("focus", testDashboardYAML)
		if assert.NoError(t, err) {
			assert.Equal(t, 1, result.Dashboard.Version)
			changed[i] = result.Changed
		}
	})
	assert.Equal(t, 1, countTrue(changed))

	// Different changes at once each get their own version.
	versions := make([]int, n)
	inParallel(n, func(i int) {
		result, err := syncBoard("focus", strings.Replace(testDashboardYAML, "Focus Dashboard", fmt.Sprintf("Focus %d", i), 1))
		if assert.NoError(t, err) {
			versions[i] = result.Dashboard.Version
		}
	})
	want := make([]int, n)
	for i := range want {
		want[i] = i + 2
	}
	assert.ElementsMatch(t, want, versions)

	// So do different dashboards.
	inParallel(n, func(i int) {
		_, err := syncBoard(fmt.Sprintf("board-%d", i), strings.Replace(testDashboardYAML, "id: focus", fmt.Sprintf("id: board-%d", i), 1))
		assert.NoError(t, err)
	})
	list, err := dashboards.List(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Len(t, list, n+1)
}

func countTrue(values []bool) int {
	n := 0
	for _, v := range values {
		if v {
			n++
		}
	}
	return n
}

func TestParallelKeyCreationAndRevocation(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	// Parallel creation stops exactly at the limit.
	created := make([]bool, service.MaxProjectKeys+20)
	keys := make([]*service.ProjectKey, len(created))
	raw := make([]string, len(created))
	inParallel(len(created), func(i int) {
		key, stored, err := deps.Projects.CreateKey(t.Context(), project.ID, fmt.Sprintf("key %d", i), service.ProjectKeyPublic)
		created[i], keys[i], raw[i] = err == nil, stored, key
		if err != nil {
			assert.ErrorIs(t, err, service.ErrProjectKeyLimit)
		}
	})
	assert.Equal(t, service.MaxProjectKeys, countTrue(created))

	// Revoking a key twice at once succeeds once, while others are being used.
	revoked := make([]bool, 2*len(keys))
	inParallel(len(revoked), func(i int) {
		k := i / 2
		if !created[k] {
			return
		}
		_ = track(t, deps, raw[k], pageViewBody).Code // either answer is fine during the race
		err := deps.Projects.RevokeKey(t.Context(), project.ID, keys[k].ID)
		revoked[i] = err == nil
		if err != nil {
			assert.ErrorIs(t, err, service.ErrProjectKeyNotFound)
		}
	})
	assert.Equal(t, service.MaxProjectKeys, countTrue(revoked))
	for i, ok := range created {
		if ok {
			assert.Equal(t, http.StatusUnauthorized, track(t, deps, raw[i], pageViewBody).Code)
		}
	}
	list, err := deps.Projects.ListKeys(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Empty(t, list)

	// Parallel rotations leave one working secret key.
	secrets := make([]string, 10)
	inParallel(len(secrets), func(i int) {
		secret, rotateErr := deps.Projects.RotateSecretKey(t.Context(), project.ID)
		assert.NoError(t, rotateErr)
		secrets[i] = secret
	})
	working := make([]bool, len(secrets))
	for i, secret := range secrets {
		_, lookupErr := deps.Projects.LookupBySecretKey(t.Context(), secret)
		working[i] = lookupErr == nil
	}
	assert.Equal(t, 1, countTrue(working))
}

func TestSecretsAreStoredHashed(t *testing.T) {
	deps := setupDeps(t)
	ctx := t.Context()
	project := createTestProject(t, deps, "Test Project")
	extra, _, err := deps.Projects.CreateKey(ctx, project.ID, "Backend", service.ProjectKeySecret)
	require.NoError(t, err)
	secrets := []string{project.SecretKey, extra, createTestToken(t, deps, project, "track"), createAdminKey(t, deps)}

	for _, table := range []string{"projects", "project_api_keys", "access_tokens", "settings"} {
		stored := dumpTable(t, deps, table)
		assert.NotEmpty(t, stored, table)
		for _, secret := range secrets {
			assert.NotContains(t, stored, secret, table)
		}
	}
}

func dumpTable(t *testing.T, deps *testDeps, table string) string {
	t.Helper()
	rows, err := deps.DB.QueryContext(t.Context(), "SELECT * FROM "+table) //nolint:unqueryvet // every column matters here
	require.NoError(t, err)
	defer rows.Close()
	columns, err := rows.Columns()
	require.NoError(t, err)
	var dump strings.Builder
	for rows.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		require.NoError(t, rows.Scan(targets...))
		fmt.Fprintln(&dump, values...)
	}
	require.NoError(t, rows.Err())
	return dump.String()
}

func TestRestartKeepsBufferedEvents(t *testing.T) {
	cfg := &config.Config{AdminPassword: testPassword, DataDir: t.TempDir(), BufferMaxSize: 1000, BufferFlushMs: 3_600_000}
	first := startServer(t, &app.Options{Config: cfg})
	project := createTestProject(t, first, "Test Project")
	for range 25 {
		requireStatus(t, track(t, first, project.PublicKey, pageViewBody), http.StatusOK)
	}
	requireStored(t, first, project.ID, 0, "events")
	require.NoError(t, first.Close(t.Context()))

	second := startServer(t, &app.Options{Config: cfg})
	defer func() { require.NoError(t, second.Close(t.Context())) }()
	count := execQuery(t, second, project.SecretKey, "page_view | last 1h | count")
	assert.InDelta(t, 25, countFromResult(t, &count), 0)
}
