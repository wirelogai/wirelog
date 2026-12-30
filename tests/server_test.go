package tests

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"wirelog/internal/app"
	"wirelog/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHealthEndpoints(t *testing.T) {
	deps := setupDeps(t)
	assert.Equal(t, "ok", send(t, deps, http.MethodGet, "/healthz", "").Body.String())
	ready := send(t, deps, http.MethodGet, "/readyz", "")
	requireStatus(t, ready, http.StatusOK)
	assert.Equal(t, "ready", ready.Body.String(), "released CLIs compare the whole answer")
}

func TestEveryResponse(t *testing.T) {
	deps := setupDeps(t)
	for _, path := range []string{"/healthz", "/login", "/missing", "/track", "/api/projects"} {
		h := send(t, deps, http.MethodGet, path, "").Header()
		assert.Equal(t, "nosniff", h.Get("X-Content-Type-Options"), path)
		assert.Equal(t, "DENY", h.Get("X-Frame-Options"), path)
		assert.Equal(t, "strict-origin-when-cross-origin", h.Get("Referrer-Policy"), path)
		assert.Equal(t, "object-src 'none'; base-uri 'none'; frame-ancestors 'none'", h.Get("Content-Security-Policy"), path)
	}
	requireStatus(t, send(t, deps, http.MethodHead, "/login", ""), http.StatusOK)
}

func TestTrackPreflight(t *testing.T) {
	deps := setupDeps(t)
	rec := send(t, deps, http.MethodOptions, "/track", "", withHeader("Origin", "https://app.example"))
	requireStatus(t, rec, http.StatusNoContent)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "Content-Type, X-API-Key", rec.Header().Get("Access-Control-Allow-Headers"))
	assert.Equal(t, "Retry-After", rec.Header().Get("Access-Control-Expose-Headers"))
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Methods"), "POST")
}

// Whatever has no route gets 404, also for the administrator.
func TestNoOtherRoutes(t *testing.T) {
	deps := setupDeps(t)
	for _, path := range []string{
		"/nothing", "/api/nothing", "/api/projects/nothing/nothing", "/public", "/public/nothing.js", "/debug/pprof/", "/.env",
	} {
		requireStatus(t, send(t, deps, http.MethodGet, path, "", deps.asAdmin), http.StatusNotFound)
	}
}

func TestIngestReady(t *testing.T) {
	var problem error
	deps := setupServer(t, func(opts *app.Options) { opts.IngestReady = func() error { return problem } })
	project := createTestProject(t, deps, "Low disk")
	key := withKey(project.PublicKey)
	paths := map[string]string{
		"/track":    `{"event_type":"signup","user_id":"u1"}`,
		"/identify": `{"user_id":"u1","device_id":"d1"}`,
	}

	problem = errors.New("disk /data is 97% full")
	for path, body := range paths {
		rec := send(t, deps, http.MethodPost, path, body, key)
		requireStatus(t, rec, http.StatusServiceUnavailable)
		assert.Equal(t, "60", rec.Header().Get("Retry-After"), path)
		assert.NotContains(t, rec.Body.String(), "/data", path)
		assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"), path)
	}
	assert.Zero(t, deps.Buffer.Len())
	requireStatus(t, send(t, deps, http.MethodPost, "/query", `{"q":"* | last 1d | count"}`, withKey(project.SecretKey)), http.StatusOK)
	ready := send(t, deps, http.MethodGet, "/readyz", "")
	requireStatus(t, ready, http.StatusOK)
	assert.Equal(t, "ready", ready.Body.String(), "a restart would not free the disk")
	ready = send(t, deps, http.MethodGet, "/readyz", "", func(r *http.Request) { r.Header.Set("Accept", "application/json") })
	requireStatus(t, ready, http.StatusOK)
	assert.JSONEq(t, `{"status":"ready","warning":"disk"}`, ready.Body.String())

	problem = nil
	for path, body := range paths {
		requireStatus(t, send(t, deps, http.MethodPost, path, body, key), http.StatusOK)
	}
	assert.Equal(t, 1, deps.Buffer.Len())
}

// Pages must work without reaching any other site.
func TestPagesLoadNothingFromOtherSites(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	resource := regexp.MustCompile(`(?:<(?:script|img|iframe|source)\b[^>]*\bsrc|<link\b[^>]*\bhref)="([^"]*)"|url\(["']?([^"')]+)|@import`)
	seen := map[string]bool{}
	check := func(path string, options ...requestOption) {
		page := send(t, deps, http.MethodGet, path, "", options...)
		requireStatus(t, page, http.StatusOK)
		for _, match := range resource.FindAllStringSubmatch(page.Body.String(), -1) {
			target := match[1] + match[2]
			if strings.HasPrefix(target, "data:") {
				continue
			}
			require.Regexp(t, "^/[^/]", target, "%s loads %s", path, match[0])
			seen[target] = true
		}
	}
	base := "/project/" + project.ID
	for _, path := range []string{
		"/dashboard", "/settings", base + "/setup", base + "/explore", base + "/settings", base + "/dashboards",
		"/public/tailwind.css", "/public/dashboard.css",
	} {
		check(path, deps.asAdmin)
	}
	check("/login")
	assert.Contains(t, seen, "/public/fonts/JetBrainsMono-Regular.woff2")
	for path := range seen {
		requireStatus(t, send(t, deps, http.MethodGet, path, ""), http.StatusOK)
	}
}

func TestStaticFiles(t *testing.T) {
	deps := setupDeps(t)
	assert.Contains(t, send(t, deps, http.MethodGet, "/public/fonts/OFL.txt", "").Body.String(), "SIL OPEN FONT LICENSE")

	first := send(t, deps, http.MethodGet, "/public/wirelog.js", "")
	requireStatus(t, first, http.StatusOK)
	assert.Equal(t, "*", first.Header().Get("Access-Control-Allow-Origin"))
	tag := first.Header().Get("ETag")
	require.NotEmpty(t, tag)
	short := send(t, deps, http.MethodGet, "/wirelog.js", "")
	assert.Equal(t, first.Body.String(), short.Body.String())
	assert.Equal(t, tag, short.Header().Get("ETag"))
	again := send(t, deps, http.MethodGet, "/public/wirelog.js", "", withHeader("If-None-Match", tag))
	requireStatus(t, again, http.StatusNotModified)
	requireStatus(t, send(t, deps, http.MethodGet, "/public/public.go", ""), http.StatusNotFound)
}

func TestQueryUser_IsRequiredOutsideDevelopment(t *testing.T) {
	cfg := &config.Config{AdminPassword: testPassword, DataDir: t.TempDir(), BufferMaxSize: 10, BufferFlushMs: 60_000}
	_, err := app.New(t.Context(), &app.Options{Config: cfg, ClickHouseDSN: testClickHouseDSN})
	require.ErrorContains(t, err, "read-only")
}
