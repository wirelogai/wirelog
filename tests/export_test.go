package tests

import (
	"io"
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

// An export runs for as long as its reader takes, so there are few at once.
func TestExport_FewAtOnce(t *testing.T) {
	deps := setupDeps(t)
	server := httptest.NewServer(deps)
	defer server.Close()
	keys := make([]string, 0, 3)
	for i := range 3 {
		project := createTestProject(t, deps, "Project "+strconv.Itoa(i))
		keys = append(keys, project.SecretKey)
		events := make([]service.EnrichedEvent, 4000)
		for j := range events {
			events[j] = service.EnrichedEvent{ProjectID: project.ID, InsertID: strconv.Itoa(j), EventType: "x", UserID: "u",
				EventProperties: map[string]string{"text": strings.Repeat(strconv.Itoa(j), 1000)}}
		}
		storeEvents(t, deps, events...)
	}
	start := func(key string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/gdpr/users/u/export", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("X-Api-Key", key)
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		return resp
	}
	status := func(key string) int {
		resp := start(key)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	first, second := start(keys[0]), start(keys[1])
	require.Equal(t, http.StatusOK, first.StatusCode)
	require.Equal(t, http.StatusOK, second.StatusCode)
	assert.Equal(t, http.StatusTooManyRequests, status(keys[0]), "one for each project")
	assert.Equal(t, http.StatusTooManyRequests, status(keys[2]), "two for all")

	body, err := io.ReadAll(first.Body)
	require.NoError(t, err)
	require.NoError(t, first.Body.Close())
	assert.Equal(t, 4000, strings.Count(string(body), "\n"))
	require.NoError(t, second.Body.Close()) // hangs up halfway
	for _, key := range keys {
		assert.Eventually(t, func() bool { return status(key) == http.StatusOK }, 10*time.Second, 50*time.Millisecond)
	}
}
