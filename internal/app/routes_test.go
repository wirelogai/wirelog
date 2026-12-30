package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"wirelog/public"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoggedPath(t *testing.T) {
	t.Parallel()

	for target, want := range map[string]string{
		"/track?key=pk_secret":                       "/track",
		"/api/gdpr/users/alice@example.com":          "/api/gdpr/users/[redacted]",
		"/api/gdpr/users/alice@example.com/export":   "/api/gdpr/users/[redacted]/export",
		"/api/gdpr/users/a%2Fb%0Aforged-line/export": "/api/gdpr/users/[redacted]/export",
		"/api/projects/1/keys/2?confirm=irrelevant":  "/api/projects/1/keys/2",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
		assert.Equal(t, want, loggedPath(req))
	}
}

func TestStaticAssetsLazyETag(t *testing.T) {
	t.Parallel()

	handler := http.StripPrefix("/public", staticAssets(http.FileServerFS(public.Files)))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/public/wirelog.js", http.NoBody)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	tag := rec.Header().Get("ETag")
	require.NotEmpty(t, tag)

	againReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/public/wirelog.js", http.NoBody)
	againReq.Header.Set("If-None-Match", tag)
	againRec := httptest.NewRecorder()
	handler.ServeHTTP(againRec, againReq)
	assert.Equal(t, http.StatusNotModified, againRec.Code)

	missingReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/public/does-not-exist.js", http.NoBody)
	missingRec := httptest.NewRecorder()
	handler.ServeHTTP(missingRec, missingReq)
	assert.Equal(t, http.StatusNotFound, missingRec.Code)
	assert.Empty(t, missingRec.Header().Get("ETag"))
}
