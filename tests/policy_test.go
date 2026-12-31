package tests

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"wirelog/internal/app"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type policyAnswer struct {
	Policy    map[string]any `json:"policy"`
	Effective map[string]any `json:"effective"`
}

func TestPolicyAPI(t *testing.T) {
	// A long cache time shows that a change does not wait for it.
	deps := setupServer(t, func(opts *app.Options) { opts.PolicyTTL = time.Hour })
	project := createTestProject(t, deps, "Test Project")
	admin := withKey(createAdminKey(t, deps))
	projectPath := "/api/admin/projects/" + project.ID + "/policy"
	put := func(path, body string) policyAnswer {
		return decodeBody[policyAnswer](t, send(t, deps, http.MethodPut, path, body, admin), http.StatusOK)
	}

	fresh := decodeBody[policyAnswer](t, send(t, deps, http.MethodGet, "/api/admin/policy", "", admin), http.StatusOK)
	assert.Empty(t, fresh.Policy)
	assert.InDelta(t, 5e9, fresh.Effective["bytes_per_day"], 0)
	assert.Equal(t, []any{}, fresh.Effective["blocked_cidrs"])

	requireStatus(t, track(t, deps, project.PublicKey, pageViewBody), http.StatusOK)
	put("/api/admin/policy", `{"ingest_enabled": false, "retention_days": 30}`)
	requireStatus(t, track(t, deps, project.PublicKey, pageViewBody), http.StatusServiceUnavailable)
	answer := put(projectPath, `{"ingest_enabled": true}`)
	assert.Equal(t, map[string]any{"ingest_enabled": true}, answer.Policy)
	assert.Equal(t, true, answer.Effective["ingest_enabled"])
	assert.InDelta(t, 30, answer.Effective["retention_days"], 0, "inherited")
	requireStatus(t, track(t, deps, project.PublicKey, pageViewBody), http.StatusOK)
	assert.Equal(t, answer, decodeBody[policyAnswer](t, send(t, deps, http.MethodGet, projectPath, "", admin), http.StatusOK))
	assert.Empty(t, put(projectPath, `{}`).Policy, "replaced, not merged")
	requireStatus(t, track(t, deps, project.PublicKey, pageViewBody), http.StatusServiceUnavailable)

	for _, body := range []string{
		``, `[]`, `null`, `{`, `{} {}`, `{"no_such_field": 1}`, `{"events_per_day": "many"}`, `{"events_per_day": 1.5}`,
		`{"events_per_day": -1, "EVENTS_PER_DAY": 1}`, `{"EVENTS_PER_DAY": 1}`, `{"events_per_day": 1, "events_per_day": 2}`,
		`{} }`, `{}]`, `{"events_per_day": 1}, "x": 1`,
		`{"events_per_day": -1}`, `{"events_per_day": null}`, `{"max_batch_size": 0}`, `{"max_request_bytes": 1000000000}`,
		`{"ip_anonymization": "some"}`, `{"blocked_cidrs": ["203.0.113.7"]}`, `{"allowed_origins": ["app.example.com"]}`,
		`{"allowed_origins": ["https://*.example.com"]}`, `{"allowed_origins": ["https://app.example.com/"]}`, `{"allowed_origins": ["https://me@app.example.com"]}`,
	} {
		rec := send(t, deps, http.MethodPut, projectPath, body, admin)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", body, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "invalid policy", body)
	}
	assert.Empty(t, decodeBody[policyAnswer](t, send(t, deps, http.MethodGet, projectPath, "", admin), http.StatusOK).Policy)

	for _, path := range []string{"/api/admin/policy", projectPath} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			requireStatus(t, send(t, deps, method, path, `{}`, withKey(project.SecretKey)), http.StatusUnauthorized)
			requireStatus(t, send(t, deps, method, path, `{}`, deps.asAdmin), http.StatusUnauthorized)
		}
	}
	requireStatus(t, send(t, deps, http.MethodPut, "/api/admin/projects/none/policy", `{}`, admin), http.StatusNotFound)
}

// Anyone who reads a page's source has the public key.
func TestBytesPerDay(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	setPolicy(t, deps, "", `{"bytes_per_day": 2000}`)
	event := `{"event_type":"big","event_properties":{"text":"` + strings.Repeat("x", 800) + `"}}`
	profile := `{"user_id":"u","user_properties":{"text":"` + strings.Repeat("x", 800) + `"}}`

	requireStatus(t, track(t, deps, project.SecretKey, event), http.StatusOK)
	requireStatus(t, send(t, deps, http.MethodPost, "/identify", profile, withKey(project.SecretKey)), http.StatusOK)
	limited := track(t, deps, project.SecretKey, event)
	requireStatus(t, limited, http.StatusTooManyRequests)
	assert.NotEmpty(t, limited.Header().Get("Retry-After"))
	requireStatus(t, send(t, deps, http.MethodPost, "/identify", profile, withKey(project.SecretKey)), http.StatusTooManyRequests)
	requireStatus(t, track(t, deps, other.PublicKey, event), http.StatusOK)
}

func TestIdentifyCountsAgainstEventLimits(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	setPolicy(t, deps, "", `{"events_per_minute": 2}`)
	identify := func() int {
		return send(t, deps, http.MethodPost, "/identify", `{"user_id":"u"}`, withKey(project.SecretKey)).Code
	}
	assert.Equal(t, http.StatusOK, identify())
	requireStatus(t, track(t, deps, project.SecretKey, pageViewBody), http.StatusOK)
	assert.Equal(t, http.StatusTooManyRequests, identify())
}

func TestIPv6CallersShareTheirNetworksLimit(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	setPolicy(t, deps, "", `{"ip_rate_per_minute": 3}`)
	status := func(ip string) int {
		return send(t, deps, http.MethodPost, "/track", pageViewBody, withKey(project.PublicKey), from(ip)).Code
	}
	for i := range 3 {
		assert.Equal(t, http.StatusOK, status("2001:db8:1:1::"+strconv.Itoa(i)))
	}
	assert.Equal(t, http.StatusTooManyRequests, status("2001:db8:1:1:ffff::1"))
	assert.Equal(t, http.StatusOK, status("2001:db8:1:2::1"))
}

func TestRequestLog_LeavesOutRoutineSuccess(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	requireStatus(t, track(t, deps, project.PublicKey, pageViewBody), http.StatusOK)
	requireStatus(t, send(t, deps, http.MethodPost, "/identify", `{"user_id":"u"}`, withKey(project.PublicKey)), http.StatusOK)
	for _, path := range []string{"/healthz", "/readyz"} {
		requireStatus(t, send(t, deps, http.MethodGet, path, ""), http.StatusOK)
	}
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	assert.Empty(t, logged.String())

	requireStatus(t, track(t, deps, "pk_wrong", pageViewBody), http.StatusUnauthorized)
	assert.Contains(t, logged.String(), "/track")
	requireStatus(t, send(t, deps, http.MethodGet, "/login", ""), http.StatusOK)
	assert.Contains(t, logged.String(), "/login")
}

// Anyone can make requests, so one must not add much to the log.
func TestRequestLog_IsShortWhateverTheCallerSends(t *testing.T) {
	deps := setupDeps(t)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	long := strings.Repeat("x", 100_000)
	requireStatus(t, send(t, deps, http.MethodGet, "/"+long, "", withHeader("X-Request-Id", "id-"+long), func(r *http.Request) { r.Host = long }), http.StatusNotFound)
	assert.Contains(t, logged.String(), "404")
	assert.NotContains(t, logged.String(), "id-")
	assert.Less(t, logged.Len(), 1000)
}

// Clients send a refused batch again, which must not use up the project's events.
func TestRefusedEventsDoNotCount(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	body := `{"events":[` + strings.Repeat(pageViewBody+",", 4) + pageViewBody + `]}`
	setPolicy(t, deps, "", fmt.Sprintf(`{"events_per_minute": 5, "bytes_per_day": %d}`, 4*len(body)))
	require.NoError(t, deps.Buffer.Shutdown(t.Context()))
	for range 4 {
		requireStatus(t, track(t, deps, project.SecretKey, body), http.StatusServiceUnavailable)
	}
	requireStatus(t, track(t, deps, project.SecretKey, body), http.StatusTooManyRequests) // the bytes do count
}

// A refused request uses nothing up, so sending too much does not cost a day.
func TestRefusedRequestsDoNotCount(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	setPolicy(t, deps, project.ID, `{"events_per_minute":10,"events_per_day":12}`)
	batch := func(n int) string {
		return `{"events":[` + strings.TrimSuffix(strings.Repeat(`{"event_type":"x"},`, n), ",") + `]}`
	}
	requireStatus(t, track(t, deps, project.SecretKey, batch(8)), http.StatusOK)
	for range 5 {
		rec := track(t, deps, project.SecretKey, batch(3))
		requireStatus(t, rec, http.StatusTooManyRequests)
		wait, err := strconv.Atoi(rec.Header().Get("Retry-After"))
		require.NoError(t, err)
		assert.True(t, wait > 0 && wait <= 60, "the minute refused it: %d", wait)
	}
	requireStatus(t, track(t, deps, project.SecretKey, batch(2)), http.StatusOK)
	setPolicy(t, deps, project.ID, `{"events_per_minute":1000,"events_per_day":12}`)
	rec := track(t, deps, project.SecretKey, batch(3))
	requireStatus(t, rec, http.StatusTooManyRequests)
	wait, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.Greater(t, wait, 60, "the day refused it")
	requireStatus(t, track(t, deps, project.SecretKey, batch(2)), http.StatusOK)
	requireStatus(t, track(t, deps, other.PublicKey, batch(8)), http.StatusOK)
}

// Everyone can have the public key, so whoever misuses it leaves the project's own
// servers half of each limit.
func TestPublicKeysGetHalfOfEachLimit(t *testing.T) {
	batch := func(n int) string {
		return `{"events":[` + strings.TrimSuffix(strings.Repeat(`{"event_type":"x"},`, n), ",") + `]}`
	}
	for _, limit := range []string{"events_per_minute", "events_per_hour", "events_per_day"} {
		t.Run(limit, func(t *testing.T) {
			deps := setupDeps(t)
			project := createTestProject(t, deps, "Test Project")
			setPolicy(t, deps, project.ID, `{"`+limit+`": 9}`)
			requireStatus(t, track(t, deps, project.PublicKey, batch(6)), http.StatusTooManyRequests)
			requireStatus(t, track(t, deps, project.PublicKey, batch(4)), http.StatusOK)
			requireStatus(t, send(t, deps, http.MethodPost, "/identify", `{"user_id":"u"}`, withKey(project.PublicKey)), http.StatusOK)
			requireStatus(t, track(t, deps, project.PublicKey, batch(1)), http.StatusTooManyRequests)
			requireStatus(t, track(t, deps, project.SecretKey, batch(4)), http.StatusOK)
			requireStatus(t, track(t, deps, project.SecretKey, batch(1)), http.StatusTooManyRequests)
		})
	}
	t.Run("secret keys may use it all", func(t *testing.T) {
		deps := setupDeps(t)
		project := createTestProject(t, deps, "Test Project")
		setPolicy(t, deps, project.ID, `{"events_per_minute": 9}`)
		requireStatus(t, track(t, deps, project.SecretKey, batch(9)), http.StatusOK)
		requireStatus(t, track(t, deps, project.PublicKey, batch(1)), http.StatusTooManyRequests)
	})
	t.Run("a limit of one", func(t *testing.T) {
		deps := setupDeps(t)
		project := createTestProject(t, deps, "Test Project")
		setPolicy(t, deps, project.ID, `{"events_per_minute": 1}`)
		requireStatus(t, track(t, deps, project.PublicKey, batch(1)), http.StatusOK)
	})
	t.Run("bytes_per_day", func(t *testing.T) {
		deps := setupDeps(t)
		project := createTestProject(t, deps, "Test Project")
		setPolicy(t, deps, project.ID, fmt.Sprintf(`{"bytes_per_day": %d}`, 4*len(batch(5))))
		for range 2 {
			requireStatus(t, track(t, deps, project.PublicKey, batch(5)), http.StatusOK)
		}
		requireStatus(t, track(t, deps, project.PublicKey, batch(5)), http.StatusTooManyRequests)
		for range 2 {
			requireStatus(t, track(t, deps, project.SecretKey, batch(5)), http.StatusOK)
		}
	})
	t.Run("events that were not stored are given back", func(t *testing.T) {
		deps := setupDeps(t)
		project := createTestProject(t, deps, "Test Project")
		setPolicy(t, deps, project.ID, `{"events_per_minute": 10}`)
		require.NoError(t, deps.Buffer.Shutdown(t.Context()))
		for range 3 {
			requireStatus(t, track(t, deps, project.PublicKey, batch(5)), http.StatusServiceUnavailable)
		}
	})
}
