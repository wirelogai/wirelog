package tests

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectPages(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	base := "/project/" + project.ID

	rec := send(t, deps, http.MethodGet, base, "", deps.asAdmin)
	requireStatus(t, rec, http.StatusSeeOther)
	assert.Equal(t, base+"/setup", rec.Header().Get("Location"))
	insertTestEvents(t, deps, project.ID, 1, "workspace-entry")
	rec = send(t, deps, http.MethodGet, base, "", deps.asAdmin)
	requireStatus(t, rec, http.StatusSeeOther)
	assert.Equal(t, base+"/dashboards", rec.Header().Get("Location"))

	for _, c := range []struct {
		view       string
		contains   []string
		notPresent []string
	}{
		{
			view:       "dashboards",
			contains:   []string{`id="wirelog-dashboards"`, `id="dashboard-switcher"`, `id="dashboard-switcher-count"`, `id="dashboard-switcher-menu"`, `id="project-dashboard-nav"`, `id="project-dashboard-sidebar-list"`, `id="dashboard-empty-state"`, `wl dashboard init --output dashboard.yaml`, `wl dashboard sync --file dashboard.yaml`, `/public/dashboard.css`, `/public/dashboard.js`, base + "/explore", base + "/setup", base + "/settings"},
			notPresent: []string{`id="explore-project-stats"`, `id="setup-agent-instructions"`, `id="settings-api-keys"`},
		},
		{
			view:       "explore",
			contains:   []string{`id="explore-activity-map"`, `id="explore-project-stats"`, `id="explore-query"`},
			notPresent: []string{`id="wirelog-dashboards"`, `id="setup-agent-instructions"`, `id="settings-api-keys"`},
		},
		{
			view:       "setup",
			contains:   []string{`id="setup-agent-instructions"`, `id="setup-automatic-events"`, `id="setup-custom-events"`, `id="setup-libraries"`, project.PublicKey},
			notPresent: []string{`id="wirelog-dashboards"`, `id="explore-project-stats"`, `id="settings-api-keys"`, "/api/admin/projects"},
		},
		{
			view:       "settings",
			contains:   []string{`id="settings-project-metadata"`, `id="settings-tokens"`, `id="settings-api-keys"`, `id="settings-danger-zone"`, project.PublicKey},
			notPresent: []string{`id="wirelog-dashboards"`, `id="explore-project-stats"`, `id="setup-agent-instructions"`},
		},
	} {
		t.Run(c.view, func(t *testing.T) {
			page := send(t, deps, http.MethodGet, base+"/"+c.view, "", deps.asAdmin)
			requireStatus(t, page, http.StatusOK)
			assert.Equal(t, "private, no-store", page.Header().Get("Cache-Control"))
			body := page.Body.String()
			assert.Contains(t, body, `data-project-view="`+c.view+`"`)
			assert.NotContains(t, body, project.SecretKey)
			for _, expected := range c.contains {
				assert.Contains(t, body, expected)
			}
			for _, unexpected := range c.notPresent {
				assert.NotContains(t, body, unexpected)
			}
		})
	}
	requireStatus(t, send(t, deps, http.MethodGet, base+"/unknown", "", deps.asAdmin), http.StatusNotFound)
}

func TestProjectPage_ShowsRetentionLimit(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	explore := func() string {
		return send(t, deps, http.MethodGet, "/project/"+project.ID+"/explore", "", deps.asAdmin).Body.String()
	}
	assert.Contains(t, explore(), "Retention Limit")
	assert.Contains(t, explore(), "Unlimited")
	setPolicy(t, deps, project.ID, `{"retention_days": 45}`)
	assert.Contains(t, explore(), "45 days")
}

func TestProjectListPage(t *testing.T) {
	deps := setupDeps(t)
	assert.Contains(t, send(t, deps, http.MethodGet, "/dashboard", "", deps.asAdmin).Body.String(), "No projects yet")

	project := createTestProject(t, deps, `<script>alert("x")</script>`)
	body := send(t, deps, http.MethodGet, "/dashboard", "", deps.asAdmin).Body.String()
	assert.Contains(t, body, `href="/project/`+project.ID+`"`)
	assert.Contains(t, body, project.PublicKey)
	assert.NotContains(t, body, project.Name)
	assert.NotContains(t, body, project.SecretKey)
}

func TestSettingsPage_AdminKeyIsNotShownAgain(t *testing.T) {
	deps := setupDeps(t)
	assert.Contains(t, send(t, deps, http.MethodGet, "/settings", "", deps.asAdmin).Body.String(), "No admin key yet")
	key := createAdminKey(t, deps)
	body := send(t, deps, http.MethodGet, "/settings", "", deps.asAdmin).Body.String()
	assert.NotContains(t, body, key)
	assert.Contains(t, body, key[:8])
	assert.Contains(t, body, "Backups are off")
	assert.Contains(t, body, "never used")

	requireStatus(t, send(t, deps, http.MethodGet, "/api/admin/projects", "", withKey(key)), http.StatusOK)
	assert.Contains(t, send(t, deps, http.MethodGet, "/settings", "", deps.asAdmin).Body.String(), "last used")
}

func TestNotFoundPage(t *testing.T) {
	deps := setupDeps(t)
	visitor := send(t, deps, http.MethodGet, "/this-route-does-not-exist", "")
	requireStatus(t, visitor, http.StatusNotFound)
	assert.Contains(t, visitor.Body.String(), "Page not found")
	assert.Contains(t, visitor.Body.String(), `href="/login"`)
	assert.Contains(t, visitor.Body.String(), "Go to login")

	missing := send(t, deps, http.MethodGet, "/project/not-a-project/settings", "", deps.asAdmin)
	requireStatus(t, missing, http.StatusNotFound)
	assert.Contains(t, missing.Body.String(), "Project not found")
	assert.Contains(t, missing.Body.String(), `href="/dashboard"`)
	assert.Contains(t, missing.Body.String(), "Go to projects")
}

func TestSettingsPage_HintsAtAnUntrustedProxy(t *testing.T) {
	deps := setupDeps(t)
	settings := func() string { return send(t, deps, http.MethodGet, "/settings", "", deps.asAdmin).Body.String() }
	assert.NotContains(t, settings(), "WIRELOG_TRUSTED_PROXIES")
	send(t, deps, http.MethodGet, "/healthz", "", from("172.18.0.2"), withHeader("X-Forwarded-For", "198.51.100.1"))
	assert.Contains(t, settings(), "WIRELOG_TRUSTED_PROXIES")
	assert.Contains(t, settings(), "172.18.0.2 sends")
}

// The administrator may use a tunnel or a private address that visitors cannot.
func TestSetupPage_AddressForBrowsers(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	inside := func(r *http.Request) { r.Host = "localhost:3000" }
	page := func(view string) string {
		return send(t, deps, http.MethodGet, "/project/"+project.ID+"/"+view, "", deps.asAdmin, inside).Body.String()
	}
	save := func(address string) int {
		return send(t, deps, http.MethodPut, "/api/instance/public-url", `{"public_url":"`+address+`"}`, deps.asAdmin).Code
	}
	const warning = "works only on this computer or network"
	setup := page("setup")
	assert.Contains(t, setup, `src="http://localhost:3000/wirelog.js"`)
	assert.Contains(t, setup, warning)
	assert.Contains(t, page("explore"), warning)

	for _, wrong := range []string{"logs.example.com", "ftp://logs.example.com", "https://", "https://logs.example.com/a//b", "https://logs.example.com/public", "https://example.com/analytics/public/", "https://logs.example.com/../x", "https://logs.example.com/a%2Fb", "https://logs.example.com/a?x", "https://logs.example.com/a#x", "https://logs.example.com/a b", `https://logs.example.com/\"><b>`, "https://u:p@logs.example.com", "https://logs.example.com?x", "javascript:alert(1)"} {
		assert.Equal(t, http.StatusBadRequest, save(wrong), wrong)
	}
	require.Equal(t, http.StatusNoContent, save(" https://logs.example.com/ "))
	setup = page("setup")
	assert.Contains(t, setup, `src="https://logs.example.com/wirelog.js"`)
	assert.Contains(t, setup, `host: "https://logs.example.com",`) // the browser package
	assert.Contains(t, setup, `host="http://localhost:3000"`)      // Python, on a server
	assert.Contains(t, setup, "curl -X POST http://localhost:3000/track")
	assert.NotContains(t, setup, warning)
	assert.Contains(t, page("explore"), `src="https://logs.example.com/wirelog.js"`)
	assert.NotContains(t, page("explore"), warning)

	require.Equal(t, http.StatusNoContent, save("https://example.com/v1/events/"))
	setup = page("setup")
	assert.Contains(t, setup, `src="https://example.com/v1/events/wirelog.js"`)
	assert.Contains(t, setup, `host: "https://example.com/v1/events",`)

	require.Equal(t, http.StatusNoContent, save(""))
	assert.Contains(t, page("setup"), warning)
	requireStatus(t, send(t, deps, http.MethodPut, "/api/instance/public-url", `{"public_url":""}`), http.StatusUnauthorized)
}
