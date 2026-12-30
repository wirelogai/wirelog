package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPublicOnly(t *testing.T) {
	t.Parallel()

	handler := PublicOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	status := func(method, target string) int {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody))
		return w.Code
	}
	for _, request := range [][2]string{
		{"POST", "/track"}, {"POST", "/track?key=pk_x"}, {"OPTIONS", "/track"}, {"POST", "/identify"}, {"OPTIONS", "/identify"},
		{"GET", "/wirelog.js"}, {"HEAD", "/wirelog.js"}, {"GET", "/wirelog.js?v=2"}, {"GET", "/public/wirelog.js"}, {"GET", "/healthz"},
	} {
		assert.Equal(t, http.StatusTeapot, status(request[0], request[1]), request)
	}
	for _, request := range [][2]string{
		{"GET", "/"}, {"GET", "/login"}, {"POST", "/login"}, {"GET", "/dashboard"}, {"GET", "/settings"}, {"GET", "/readyz"},
		{"POST", "/query"}, {"OPTIONS", "/query"}, {"GET", "/api/projects"}, {"POST", "/api/admin/backup"}, {"DELETE", "/api/gdpr/users/a"},
		{"GET", "/track"}, {"DELETE", "/track"}, {"POST", "/wirelog.js"}, {"GET", "/public/dashboard.js"}, {"GET", "/public/llms.txt"},
		// Nothing that another reading of the path could turn into an allowed one.
		{"POST", "/track/"}, {"POST", "//track"}, {"POST", "/track/../query"}, {"GET", "/public/../login"}, {"POST", "/TRACK"}, {"POST", "/track%2F..%2Fquery"},
	} {
		assert.Equal(t, http.StatusNotFound, status(request[0], request[1]), request)
	}
}
