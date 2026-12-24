package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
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
