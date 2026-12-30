package tests

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"wirelog/internal/app"
	"wirelog/internal/auth"
	"wirelog/internal/config"
	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	trustedProxy = "10.0.0.1"
	formType     = "application/x-www-form-urlencoded"
)

func trustProxy(cfg *config.Config) {
	cfg.TrustedProxies = []*net.IPNet{{IP: net.ParseIP(trustedProxy).To4(), Mask: net.CIDRMask(32, 32)}}
}

func from(ip string) requestOption {
	return func(r *http.Request) { r.RemoteAddr = net.JoinHostPort(ip, "1234") }
}

func signIn(t *testing.T, h http.Handler, password string, options ...requestOption) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"password": {password}}.Encode()
	return send(t, h, http.MethodPost, "/login", form, append(options, withHeader("Content-Type", formType))...)
}

func withCookie(cookie *http.Cookie) requestOption {
	return func(r *http.Request) { r.AddCookie(cookie) }
}

func TestSignIn(t *testing.T) {
	deps := setupDeps(t)

	for _, path := range []string{"/dashboard", "/settings", "/project/x", "/project/x/settings"} {
		rec := send(t, deps, http.MethodGet, path, "")
		requireStatus(t, rec, http.StatusSeeOther)
		assert.Equal(t, "/login", rec.Header().Get("Location"))
	}
	rec := send(t, deps, http.MethodGet, "/api/projects", "")
	requireStatus(t, rec, http.StatusUnauthorized)
	assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))

	for _, wrong := range []string{"", "wrong", testPassword + " ", strings.ToUpper(testPassword)} {
		rec = signIn(t, deps, wrong)
		requireStatus(t, rec, http.StatusUnauthorized)
		assert.Contains(t, rec.Body.String(), "Incorrect password")
		assert.Empty(t, rec.Result().Cookies())
	}

	rec = signIn(t, deps, testPassword)
	requireStatus(t, rec, http.StatusSeeOther)
	assert.Equal(t, "/dashboard", rec.Header().Get("Location"))
	cookie, err := sessionCookie(rec)
	require.NoError(t, err)
	assert.True(t, cookie.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
	requireStatus(t, send(t, deps, http.MethodGet, "/dashboard", "", withCookie(cookie)), http.StatusOK)
	requireStatus(t, send(t, deps, http.MethodGet, "/login", "", withCookie(cookie)), http.StatusSeeOther)

	// Neither a changed expiry nor a changed signature is accepted.
	parts := strings.Split(cookie.Value, ".")
	require.Len(t, parts, 3)
	id, expires, signature := parts[0], parts[1], parts[2]
	unix, err := strconv.ParseInt(expires, 10, 64)
	require.NoError(t, err)
	for _, forged := range []string{id + "." + strconv.FormatInt(unix+1, 10) + "." + signature, id + "." + expires + ".", expires, signature, ""} {
		forgedCookie := &http.Cookie{Name: auth.CookieName, Value: forged}
		requireStatus(t, send(t, deps, http.MethodGet, "/api/projects", "", withCookie(forgedCookie)), http.StatusUnauthorized)
	}
}

func TestSignOut_EndsTheSessionOnTheServer(t *testing.T) {
	deps := setupDeps(t)
	mine, err := sessionCookie(signIn(t, deps, testPassword))
	require.NoError(t, err)
	other, err := sessionCookie(signIn(t, deps, testPassword))
	require.NoError(t, err)
	status := func(cookie *http.Cookie) int {
		return send(t, deps, http.MethodGet, "/api/projects", "", withCookie(cookie)).Code
	}
	require.Equal(t, http.StatusOK, status(mine))

	for range 2 { // a second click, or a copy of the cookie
		rec := send(t, deps, http.MethodPost, "/logout", "", withCookie(mine))
		requireStatus(t, rec, http.StatusSeeOther)
		cleared, clearErr := sessionCookie(rec)
		require.NoError(t, clearErr)
		assert.Negative(t, cleared.MaxAge)
		assert.Equal(t, http.StatusUnauthorized, status(mine), "the browser may still have the cookie")
	}
	assert.Equal(t, http.StatusOK, status(other), "other browsers stay signed in")
	requireStatus(t, send(t, deps, http.MethodPost, "/logout", ""), http.StatusSeeOther)
}

func TestSignIn_SessionsSurviveRestartButNotPasswordChange(t *testing.T) {
	cfg := &config.Config{AdminPassword: testPassword, DataDir: t.TempDir(), BufferMaxSize: 10, BufferFlushMs: 60_000}
	request := func(cookie *http.Cookie) (*http.Cookie, int) {
		deps := startServer(t, &app.Options{Config: cfg})
		defer func() { require.NoError(t, deps.Close(t.Context())) }()
		if cookie == nil {
			signedIn, err := sessionCookie(signIn(t, deps, cfg.AdminPassword))
			require.NoError(t, err)
			cookie = signedIn
		}
		return cookie, send(t, deps, http.MethodGet, "/api/projects", "", withCookie(cookie)).Code
	}

	cookie, status := request(nil)
	assert.Equal(t, http.StatusOK, status)
	_, status = request(cookie)
	assert.Equal(t, http.StatusOK, status, "a restart keeps sessions")

	cfg.AdminPassword = "a different password"
	_, status = request(cookie)
	assert.Equal(t, http.StatusUnauthorized, status, "a new password ends sessions")
	_, status = request(nil)
	assert.Equal(t, http.StatusOK, status)
}

func TestSignIn_Throttling(t *testing.T) {
	deps := setupDeps(t, trustProxy)
	known := withKnownBrowser(t, deps)
	withinOneMinute(t)
	attempts := func(options ...requestOption) int {
		for n := range 200 {
			if signIn(t, deps, "wrong", options...).Code == http.StatusTooManyRequests {
				return n
			}
		}
		return 200
	}

	assert.Equal(t, 10, attempts(from("203.0.113.1")))
	rec := signIn(t, deps, testPassword, from("203.0.113.1"))
	requireStatus(t, rec, http.StatusTooManyRequests)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	requireStatus(t, signIn(t, deps, testPassword, from("203.0.113.2")), http.StatusSeeOther)

	// A direct caller cannot pretend to be many callers.
	for i := range 10 {
		forged := withHeader("X-Forwarded-For", "198.51.100."+strconv.Itoa(i))
		requireStatus(t, signIn(t, deps, "wrong", from("203.0.113.3"), forged), http.StatusUnauthorized)
	}
	requireStatus(t, signIn(t, deps, "wrong", from("203.0.113.3"), withHeader("X-Forwarded-For", "198.51.100.99")), http.StatusTooManyRequests)
	// Neither can one behind a trusted proxy, which appends the address it saw.
	for i := range 10 {
		forged := withHeader("X-Forwarded-For", "198.51.100."+strconv.Itoa(i)+", 203.0.113.4")
		requireStatus(t, signIn(t, deps, "wrong", from(trustedProxy), forged), http.StatusUnauthorized)
	}
	requireStatus(t, signIn(t, deps, "wrong", from("203.0.113.4")), http.StatusTooManyRequests)

	// Many addresses together run into the instance-wide limit.
	limited := false
	for i := range 100 {
		limited = signIn(t, deps, "wrong", from("192.0.2."+strconv.Itoa(i))).Code == http.StatusTooManyRequests
		if limited {
			break
		}
	}
	assert.True(t, limited)
	requireStatus(t, signIn(t, deps, testPassword, from("192.0.2.200")), http.StatusTooManyRequests)
	// That must not lock out someone who has signed in before, though guessing stays slow.
	requireStatus(t, signIn(t, deps, testPassword, from("192.0.2.201"), known), http.StatusSeeOther)
	assert.Equal(t, 9, attempts(from("192.0.2.201"), known))
}

// withKnownBrowser signs in, and returns the cookie that says so afterward.
func withKnownBrowser(t *testing.T, deps *testDeps) requestOption {
	t.Helper()
	for _, cookie := range signIn(t, deps, testPassword, from("198.51.100.200")).Result().Cookies() {
		if cookie.Name == auth.KnownCookieName {
			return withCookie(cookie)
		}
	}
	t.Fatal("signing in left no cookie for later")
	return nil
}

// Any number of strangers, and cookies they planted, must not lock out the
// administrator.
func TestSignIn_StrangersCannotLockOutAKnownBrowser(t *testing.T) {
	deps := setupDeps(t)
	known := withKnownBrowser(t, deps)
	for i := range 30_000 { // more than the limiter remembers
		signIn(t, deps, "wrong", from("10."+strconv.Itoa(i>>16)+"."+strconv.Itoa(i>>8&255)+"."+strconv.Itoa(i&255)))
	}
	requireStatus(t, signIn(t, deps, testPassword, from("192.0.2.1")), http.StatusTooManyRequests)
	planted := withCookie(&http.Cookie{Name: auth.KnownCookieName, Value: "planted"})
	requireStatus(t, signIn(t, deps, testPassword, from("192.0.2.1"), planted), http.StatusTooManyRequests)
	requireStatus(t, signIn(t, deps, testPassword, from("192.0.2.1"), planted, known), http.StatusSeeOther)
}

// Whoever restores a backup may not know who was signed in when it was taken.
func TestEndAllSessions(t *testing.T) {
	cfg := &config.Config{AdminPassword: testPassword, DataDir: t.TempDir(), BufferMaxSize: 10, BufferFlushMs: 60_000}
	deps := startServer(t, &app.Options{Config: cfg})
	cookie, err := sessionCookie(signIn(t, deps, testPassword))
	require.NoError(t, err)
	requireStatus(t, send(t, deps, http.MethodGet, "/api/projects", "", withCookie(cookie)), http.StatusOK)
	require.NoError(t, service.NewInstanceService(deps.DB).EndAllSessions(t.Context()))
	require.NoError(t, deps.Close(t.Context()))

	deps = startServer(t, &app.Options{Config: cfg})
	requireStatus(t, send(t, deps, http.MethodGet, "/api/projects", "", withCookie(cookie)), http.StatusUnauthorized)
	requireStatus(t, signIn(t, deps, testPassword), http.StatusSeeOther)
	require.NoError(t, deps.Close(t.Context()))
}

// Keys that were revoked after the backup work again.
func TestSettingsPage_RemindsOfOldKeysAfterARestore(t *testing.T) {
	deps := setupDeps(t)
	settings := func() string { return send(t, deps, http.MethodGet, "/settings", "", deps.asAdmin).Body.String() }
	assert.NotContains(t, settings(), `id="restored"`)
	require.NoError(t, deps.Instance.EndAllSessions(t.Context()))
	assert.Contains(t, settings(), `id="restored"`)
	_, err := deps.DB.ExecContext(t.Context(), "UPDATE settings SET value = $1 WHERE key = 'restored_at'", time.Now().AddDate(0, 0, -31).UnixMilli())
	require.NoError(t, err)
	assert.NotContains(t, settings(), `id="restored"`)
}

// A proxy that is not trusted may still have used HTTPS, and the browser says so.
func TestSignIn_SecureCookieWhenThePageUsedHTTPS(t *testing.T) {
	deps := setupDeps(t)
	for origin, want := range map[string]bool{"https://example.com": true, "http://example.com": false} {
		cookie, err := sessionCookie(signIn(t, deps, testPassword, withHeader("Origin", origin)))
		require.NoError(t, err)
		assert.Equal(t, want, cookie.Secure, origin)
	}
}

func TestForwardedProto(t *testing.T) {
	deps := setupDeps(t, trustProxy)
	project := createTestProject(t, deps, "Test Project")
	https := withHeader("X-Forwarded-Proto", "https")

	for _, c := range []struct {
		name    string
		options []requestOption
		secure  bool
	}{
		{"plain HTTP", nil, false},
		{"forged by the caller", []requestOption{from("203.0.113.9"), https}, false},
		{"from the trusted proxy", []requestOption{from(trustedProxy), https}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := signIn(t, deps, testPassword, c.options...)
			cookie, err := sessionCookie(rec)
			require.NoError(t, err)
			assert.Equal(t, c.secure, cookie.Secure)
			assert.Equal(t, c.secure, rec.Header().Get("Strict-Transport-Security") != "")

			page := send(t, deps, http.MethodGet, "/project/"+project.ID+"/setup", "", append(c.options, deps.asAdmin)...)
			assert.Equal(t, c.secure, strings.Contains(page.Body.String(), `src="https://example.com/wirelog.js"`))
		})
	}
}

// The address stored with events is the caller's, not one the caller invents.
func TestForwardedFor(t *testing.T) {
	deps := setupDeps(t, trustProxy)
	project := createTestProject(t, deps, "Test Project")
	for name, c := range map[string]struct{ peer, header, want string }{
		"forged":              {"203.0.113.9", "198.51.100.7", "203.0.113.9"},
		"proxied":             {trustedProxy, "198.51.100.7", "198.51.100.7"},
		"proxied_and_forged":  {trustedProxy, "1.2.3.4, 198.51.100.7", "198.51.100.7"},
		"proxied_unparseable": {trustedProxy, "1.2.3.4, garbage", trustedProxy},
	} {
		rec := send(t, deps, http.MethodPost, "/track", `{"event_type":"`+name+`"}`,
			withKey(project.PublicKey), from(c.peer), withHeader("X-Forwarded-For", c.header))
		requireStatus(t, rec, http.StatusOK)
		require.NoError(t, deps.Buffer.Flush(t.Context()))
		result := execQuery(t, deps, project.SecretKey, name+" | last 1h | list")
		require.Len(t, result.Rows, 1)
		assert.Equal(t, c.want, result.Rows[0]["_ip"], name)
	}
}

func TestHashedAddresses(t *testing.T) {
	first, second := setupDeps(t), setupDeps(t)
	hash := func(deps *testDeps, project *testProject, ip string) any {
		event := "event_" + strings.ReplaceAll(ip, ".", "_")
		requireStatus(t, send(t, deps, http.MethodPost, "/track", `{"event_type":"`+event+`"}`, withKey(project.PublicKey), from(ip)), http.StatusOK)
		require.NoError(t, deps.Buffer.Flush(t.Context()))
		result := execQuery(t, deps, project.SecretKey, event+" | last 1h | list")
		require.NotEmpty(t, result.Rows)
		assert.Len(t, result.Rows[0]["_ip"], 64)
		return result.Rows[0]["_ip"]
	}
	for _, deps := range []*testDeps{first, second} {
		setPolicy(t, deps, "", `{"ip_anonymization":"hash"}`)
	}
	project := createTestProject(t, first, "Test Project")
	known := hash(first, project, "203.0.113.9")
	assert.Equal(t, known, hash(first, project, "203.0.113.9"))
	assert.NotEqual(t, known, hash(first, project, "203.0.113.10"))
	assert.NotEqual(t, known, hash(first, createTestProject(t, first, "Other"), "203.0.113.9"))
	assert.NotEqual(t, known, hash(second, createTestProject(t, second, "Other server"), "203.0.113.9"))
}

func TestCrossOriginRequests(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	attacker := withHeader("Origin", "https://attacker.example")
	fetchMetadata := withHeader("Sec-Fetch-Site", "cross-site")
	queryBody := `{"q":"* | count","format":"json"}`

	// Another site cannot use the administrator's session.
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/projects", `{"name":"x"}`},
		{http.MethodPost, "/api/projects/" + project.ID + "/query", queryBody},
		{http.MethodPost, "/api/instance/admin-key", ""},
		{http.MethodDelete, "/api/projects/" + project.ID, `{"project_name":"Test Project","project_name_confirm":"Test Project"}`},
		{http.MethodPost, "/login", "password=x"},
		{http.MethodPost, "/logout", ""},
	} {
		requireStatus(t, send(t, deps, c.method, c.path, c.body, deps.asAdmin, attacker), http.StatusForbidden)
		requireStatus(t, send(t, deps, c.method, c.path, c.body, deps.asAdmin, fetchMetadata), http.StatusForbidden)
	}
	rec := send(t, deps, http.MethodGet, "/api/projects", "", deps.asAdmin, attacker)
	requireStatus(t, rec, http.StatusForbidden)
	assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))

	// The page's own origin works even when a proxy we do not know ended TLS.
	own := withHeader("Origin", "https://example.com")
	requireStatus(t, send(t, deps, http.MethodPost, "/api/projects/"+project.ID+"/query", queryBody, deps.asAdmin, own), http.StatusOK)

	// Any site may send events, but not run queries.
	tracked := send(t, deps, http.MethodPost, "/track", pageViewBody, withKey(project.PublicKey), attacker)
	requireStatus(t, tracked, http.StatusOK)
	assert.Equal(t, "*", tracked.Header().Get("Access-Control-Allow-Origin"))
	queried := send(t, deps, http.MethodPost, "/query", queryBody, withKey(project.SecretKey), attacker)
	requireStatus(t, queried, http.StatusForbidden)
	requireStatus(t, send(t, deps, http.MethodOptions, "/query", "", attacker), http.StatusForbidden)

	// Unless the policy allows its origin.
	setPolicy(t, deps, "", `{"allowed_origins":["https://attacker.example"]}`)
	queried = send(t, deps, http.MethodPost, "/query", queryBody, withKey(project.SecretKey), attacker)
	requireStatus(t, queried, http.StatusOK)
	assert.Equal(t, "https://attacker.example", queried.Header().Get("Access-Control-Allow-Origin"))
	requireStatus(t, send(t, deps, http.MethodOptions, "/query", "", attacker), http.StatusNoContent)

	// A page opened from a file has the origin "null", which only "*" allows.
	file := withHeader("Origin", "null")
	requireStatus(t, send(t, deps, http.MethodPost, "/query", queryBody, withKey(project.SecretKey), file), http.StatusForbidden)
	setPolicy(t, deps, "", `{"allowed_origins":["*"]}`)
	requireStatus(t, send(t, deps, http.MethodPost, "/query", queryBody, withKey(project.SecretKey), file), http.StatusOK)
}

// Caches do not know that X-API-Key makes an answer private.
func TestKeyAnswers_AreNotCached(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	secret, admin := withKey(project.SecretKey), withKey(createAdminKey(t, deps))
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"track":    track(t, deps, project.PublicKey, pageViewBody),
		"query":    query(t, deps, project.SecretKey, "* | count", "json"),
		"projects": send(t, deps, http.MethodGet, "/api/admin/projects", "", admin),
		"refused":  send(t, deps, http.MethodGet, "/api/admin/projects", "", secret),
	} {
		assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"), name)
		assert.Equal(t, "Retry-After", rec.Header().Get("Access-Control-Expose-Headers"), name)
	}
}

func TestSignOut_CanBeRetriedAfterAFailure(t *testing.T) {
	deps := setupDeps(t)
	signIn := send(t, deps, http.MethodPost, "/login", "password="+url.QueryEscape(testPassword), withHeader("Content-Type", "application/x-www-form-urlencoded"))
	requireStatus(t, signIn, http.StatusSeeOther)
	browser := func(r *http.Request) {
		for _, cookie := range signIn.Result().Cookies() {
			r.AddCookie(cookie)
		}
	}
	rename := func(from, to string) {
		_, err := deps.DB.ExecContext(t.Context(), "ALTER TABLE "+from+" RENAME TO "+to)
		require.NoError(t, err)
	}
	rename("ended_sessions", "away")
	failed := send(t, deps, http.MethodPost, "/logout", "", browser)
	requireStatus(t, failed, http.StatusInternalServerError)
	assert.Empty(t, failed.Result().Cookies(), "the browser still has the session that it must end")
	rename("away", "ended_sessions")

	done := send(t, deps, http.MethodPost, "/logout", "", browser)
	requireStatus(t, done, http.StatusSeeOther)
	require.Len(t, done.Result().Cookies(), 1)
	assert.Negative(t, done.Result().Cookies()[0].MaxAge)
	assert.NotEqual(t, http.StatusOK, send(t, deps, http.MethodGet, "/dashboard", "", browser).Code)
}
