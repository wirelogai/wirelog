package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCLI runs the wl command against this server.
func TestCLI(t *testing.T) {
	deps := setupDeps(t)
	server := httptest.NewServer(deps)
	defer server.Close()
	adminKey := createAdminKey(t, deps)

	home := t.TempDir()
	wl := filepath.Join(home, "wl")
	build := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", wl, ".")
	build.Dir = filepath.Join("..", "tools", "cli")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))

	run := func(key string, args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), wl, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home, "PATH=" + os.Getenv("PATH"), "WIRELOG_HOST=" + server.URL, "WIRELOG_API_KEY=" + key}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, runErr := cmd.Output()
		if runErr != nil {
			return stderr.String(), runErr
		}
		return string(out), nil
	}
	decode := func(v any, key string, args ...string) {
		t.Helper()
		out, runErr := run(key, append(args, "--json")...)
		require.NoError(t, runErr, out)
		require.NoError(t, json.Unmarshal([]byte(out), v), out)
	}

	var created, got, rotated projectBody
	decode(&created, adminKey, "project", "create", "From the CLI")
	assert.Equal(t, "From the CLI", created.Name)
	require.NotNil(t, created.SecretKey)

	decode(&got, adminKey, "project", "get", created.ID)
	assert.Equal(t, created.PublicKey, got.PublicKey)
	table, err := run(adminKey, "project", "get", created.ID, "--format", "table")
	require.NoError(t, err)
	assert.Contains(t, table, "Public Key")
	assert.NotContains(t, table, "Secret Key")

	list, err := run(adminKey, "project", "list")
	require.NoError(t, err)
	assert.Contains(t, list, created.ID)

	tracked, err := run(created.PublicKey, "track", "cli_event", "--user-id", "u1")
	require.NoError(t, err, tracked)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	result, err := run(*created.SecretKey, "query", "cli_event | last 1h | count")
	require.NoError(t, err, result)
	assert.Contains(t, result, "1")

	usage, err := run(adminKey, "project", "usage", created.ID, "--format", "table")
	require.NoError(t, err)
	assert.Contains(t, usage, "Events Ingested")

	dashboard := filepath.Join(home, "dashboard.yaml")
	require.NoError(t, os.WriteFile(dashboard, []byte(testDashboardYAML), 0o600))
	for _, args := range [][]string{{}, {"--visibility", "personal"}, {"--visibility", "project"}} {
		synced, syncErr := run(*created.SecretKey, append([]string{"dashboard", "sync", "--file", dashboard, "--format", "table"}, args...)...)
		require.NoError(t, syncErr, synced)
		assert.Contains(t, synced, "focus")
		assert.Contains(t, synced, "v1")
	}

	decode(&rotated, adminKey, "project", "rotate-secret-key", created.ID, "--yes")
	require.NotNil(t, rotated.SecretKey)
	refused, err := run(*created.SecretKey, "query", "* | count")
	require.Error(t, err)
	assert.Contains(t, refused, "secret key (sk_)")
	refused, err = run(*rotated.SecretKey, "project", "list")
	require.Error(t, err)
	assert.Contains(t, refused, "admin key (ak_)")

	exported, err := run(*rotated.SecretKey, "gdpr", "export", "u1")
	require.NoError(t, err, exported)
	assert.Contains(t, exported, "cli_event")
	erased, err := run(*rotated.SecretKey, "gdpr", "delete", "u1", "--yes")
	require.NoError(t, err, erased)
	requireStored(t, deps, created.ID, 0, "events")

	deleted, err := run(adminKey, "project", "delete", created.ID, "--yes")
	require.NoError(t, err, deleted)
	requireStatus(t, send(t, deps, http.MethodGet, "/api/projects/"+created.ID, "", deps.asAdmin), http.StatusNotFound)
}
