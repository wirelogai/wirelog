package tests

import (
	"net/http"
	"testing"
	"time"

	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenService_Expiry(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")

	past := time.Now().Add(-time.Hour)
	raw, _, err := deps.Tokens.Create(t.Context(), project.ID, "Expired", []string{"track"}, &past)
	require.NoError(t, err)
	_, _, err = deps.Tokens.Lookup(t.Context(), raw)
	require.ErrorIs(t, err, service.ErrTokenExpired)
	requireStatus(t, track(t, deps, raw, pageViewBody), http.StatusUnauthorized)
}

func TestPolicyCache(t *testing.T) {
	deps := setupDeps(t)
	ctx := t.Context()
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")

	global, err := deps.Policies.Global(ctx)
	require.NoError(t, err)
	assert.Positive(t, global.EventsPerMinute)
	assert.True(t, global.IngestEnabled)
	assert.True(t, global.QueryEnabled)

	// Projects overlay the instance-wide policy, which overlays the defaults.
	setPolicy(t, deps, "", `{"ingest_enabled": false, "allowed_origins": ["https://a.example", "https://b.example"]}`)
	setPolicy(t, deps, project.ID, `{"query_enabled": false, "allowed_origins": ["https://c.example"]}`)
	pol, err := deps.Policies.ForProject(ctx, project.ID)
	require.NoError(t, err)
	assert.False(t, pol.IngestEnabled)
	assert.False(t, pol.QueryEnabled)
	assert.Equal(t, []string{"https://c.example"}, pol.AllowedOrigins)
	assert.Equal(t, global.EventsPerMinute, pol.EventsPerMinute)

	pol, err = deps.Policies.ForProject(ctx, other.ID)
	require.NoError(t, err)
	assert.True(t, pol.QueryEnabled)
	assert.Equal(t, []string{"https://a.example", "https://b.example"}, pol.AllowedOrigins, "a project's list must not leak into the instance-wide one")

	requireStatus(t, track(t, deps, other.PublicKey, pageViewBody), http.StatusServiceUnavailable)
	requireStatus(t, query(t, deps, project.SecretKey, "* | count", "json"), http.StatusServiceUnavailable)
}
