package tests

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"wirelog/internal/app"
	"wirelog/internal/config"
	"wirelog/internal/middleware"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One batch is shared by every project, so no date a client can send may make
// ClickHouse refuse it.
func TestTrack_DatesNeverBlockOtherEvents(t *testing.T) {
	deps := setupDeps(t)
	attacker, other, visited := createTestProject(t, deps, "Attacker"), createTestProject(t, deps, "Other"), createTestProject(t, deps, "Visited")
	dates := []string{
		"0001-01-01T00:00:00Z", "1000-01-01T00:00:00Z", "1800-01-01T00:00:00Z", "1950-01-01T00:00:00Z", "2014-12-31T23:59:59Z",
		"2299-12-31T00:00:00Z", "9999-12-31T23:59:59Z", "yesterday", time.Now().Add(25 * time.Hour).Format(time.RFC3339),
	}
	// As many months as one request can hold.
	for month := range 2000 - len(dates) {
		dates = append(dates, time.Date(1971, time.Month(1+month), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339))
	}
	events := make([]map[string]any, len(dates))
	for i, date := range dates {
		events[i] = map[string]any{"event_type": "x", "time": date, "insert_id": strconv.Itoa(i)}
	}
	body := string(mustJSON(t, map[string]any{"events": events}))
	requireStatus(t, track(t, deps, attacker.SecretKey, body), http.StatusOK)
	requireStatus(t, track(t, deps, visited.PublicKey, body), http.StatusOK)
	kept := time.Now().Add(-400 * 24 * time.Hour).UTC().Truncate(time.Second)
	requireStatus(t, track(t, deps, other.SecretKey, `{"event_type":"x","time":"`+kept.Format(time.RFC3339)+`"}`), http.StatusOK)

	require.NoError(t, deps.Buffer.Flush(t.Context()))
	requireStored(t, deps, attacker.ID, uint64(len(dates)), "events", "events_by_user")
	var stored, earliest, latest time.Time
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT any(time) FROM events WHERE project_id = ?", other.ID).Scan(&stored))
	assert.Equal(t, kept, stored.UTC(), "a believable time is kept")
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT min(time), max(time) FROM events WHERE project_id = ?", attacker.ID).Scan(&earliest, &latest))
	assert.GreaterOrEqual(t, earliest.Year(), 2015)
	assert.WithinDuration(t, time.Now(), latest, 24*time.Hour)
	// Every month makes each deletion slower, in all projects.
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT min(time) FROM events WHERE project_id = ?", visited.ID).Scan(&earliest))
	assert.WithinDuration(t, time.Now(), earliest, 31*24*time.Hour, "a visitor cannot add months")
}

// Requests that announce more than they send hold memory until they are cut off. The
// address that sends them has to make room, and nobody else.
func TestIntake_SlowBodies(t *testing.T) {
	proxies, err := middleware.ParseCIDRs("127.0.0.0/8")
	require.NoError(t, err)
	deps := setupDeps(t, func(c *config.Config) { c.TrustedProxies = proxies })
	server := httptest.NewServer(deps)
	t.Cleanup(server.Close)
	site, other := createTestProject(t, deps, "Site"), createTestProject(t, deps, "Other")
	const (
		size = 64 << 10 // larger ones would also be refused for being slow
		sent = size - 4096
		slow = 200
		fit  = 8 << 20 / sent
	)
	refused := make(chan int, slow)
	for range slow {
		conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		go func() {
			_, _ = fmt.Fprintf(conn, "POST /track HTTP/1.1\r\nHost: wirelog\r\nX-Forwarded-For: 203.0.113.1\r\nX-Api-Key: %s\r\nContent-Length: %d\r\n\r\n", site.PublicKey, size)
			_, _ = conn.Write(bytes.Repeat([]byte(" "), sent)) // fails when the server has had enough
			resp, readErr := http.ReadResponse(bufio.NewReader(conn), nil)
			if readErr != nil {
				refused <- 0 // cut off while it was still sending
				return
			}
			_ = resp.Body.Close()
			refused <- resp.StatusCode
		}()
	}
	for range slow - fit { // the others wait for the rest of theirs
		select {
		case status := <-refused:
			assert.Contains(t, []int{0, http.StatusServiceUnavailable}, status)
		case <-time.After(time.Minute):
			require.FailNow(t, "one address holds more than its share")
		}
	}
	for _, key := range []string{site.PublicKey, other.PublicKey} {
		for _, address := range []string{"203.0.113.1", "203.0.113.2"} {
			for path, body := range map[string]string{"/track": `{"event_type":"x"}`, "/identify": `{"user_id":"u"}`} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("X-Api-Key", key)
				req.Header.Set("X-Forwarded-For", address)
				resp, err := server.Client().Do(req)
				require.NoError(t, err)
				_ = resp.Body.Close()
				assert.Equal(t, http.StatusOK, resp.StatusCode, "%s from %s", path, address)
			}
		}
	}
}

// ClickHouse refuses some event for a reason nobody thought of.
func TestTrack_RefusedEventsAreLeftOut(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	require.NoError(t, deps.CH.Exec(t.Context(), "ALTER TABLE events ADD CONSTRAINT test_poison CHECK event_type != 'poison'"))
	defer func() {
		require.NoError(t, deps.CH.Exec(t.Context(), "ALTER TABLE events DROP CONSTRAINT IF EXISTS test_poison"))
		require.NoError(t, deps.CH.Exec(t.Context(), "ALTER TABLE events DROP CONSTRAINT IF EXISTS test_broken"))
	}()
	sendEvents := func(types ...string) {
		for _, eventType := range types {
			requireStatus(t, track(t, deps, project.PublicKey, fmt.Sprintf(`{"event_type":%q,"insert_id":%q}`, eventType, uuid.NewString())), http.StatusOK)
		}
	}
	erase := func() int {
		return send(t, deps, http.MethodDelete, "/api/gdpr/users/u", "", withKey(project.SecretKey)).Code
	}
	// When ClickHouse refuses everything, that is not the events' fault.
	require.NoError(t, deps.CH.Exec(t.Context(), "ALTER TABLE events ADD CONSTRAINT test_broken CHECK event_type = ''"))
	sendEvents("fine", "poison")
	require.Error(t, deps.Buffer.Flush(t.Context()))
	assert.Equal(t, 2, deps.Buffer.Len())
	require.NoError(t, deps.CH.Exec(t.Context(), "ALTER TABLE events DROP CONSTRAINT test_broken"))
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	requireStored(t, deps, project.ID, 1, "events")

	// Refused events alone hold up neither a backup, which flushes first, nor an erasure.
	sendEvents("poison", "poison")
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	assert.Zero(t, deps.Buffer.Len())
	sendEvents("poison")
	assert.Equal(t, http.StatusOK, erase())

	sendEvents("fine", "poison", "fine", "fine")
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	assert.Zero(t, deps.Buffer.Len())
	requireStored(t, deps, project.ID, 4, "events", "events_by_user")
	usage, err := deps.Usage.List(t.Context(), project.ID, "2000-01-01", "2100-01-01")
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.EqualValues(t, 4, usage[0].EventsIngested)
}

func TestIntake_Sizes(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	const most = 512
	for _, field := range []string{"user_id", "device_id", "session_id", "insert_id"} {
		for size, want := range map[int]int{most: 1, most + 1: 0} {
			body := string(mustJSON(t, map[string]any{"event_type": "x", field: strings.Repeat("a", size)}))
			assert.Equal(t, want, decodeBody[map[string]int](t, track(t, deps, project.PublicKey, body), http.StatusOK)["accepted"], "%s of %d bytes", field, size)
		}
	}
	for _, field := range []string{"user_id", "device_id"} {
		body := map[string]any{"user_id": "u", field: strings.Repeat("a", most+1)}
		requireStatus(t, send(t, deps, http.MethodPost, "/identify", string(mustJSON(t, body)), withKey(project.PublicKey)), http.StatusBadRequest)
	}

	long := strings.Repeat("é", 5000)
	rec := send(t, deps, http.MethodPost, "/track", string(mustJSON(t, map[string]any{"event_type": "long", "library": long})),
		withKey(project.PublicKey), withHeader("User-Agent", long))
	requireStatus(t, rec, http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	var agent, library string
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT _ua, _library FROM events WHERE project_id = ? AND event_type = 'long'", project.ID).Scan(&agent, &library))
	assert.Equal(t, long[:1024], agent)
	assert.Equal(t, long[:128], library)
}

func TestIntake_GeoValuesAreShort(t *testing.T) {
	proxies, err := middleware.ParseCIDRs("192.0.2.0/24")
	require.NoError(t, err)
	deps := setupDeps(t, func(c *config.Config) { c.TrustedProxies, c.CloudflareLocation = proxies, true })
	project := createTestProject(t, deps, "Test Project")
	requireStatus(t, send(t, deps, http.MethodPost, "/track", `{"event_type":"x","origin":"client"}`,
		withKey(project.PublicKey), withHeader("CF-IPCity", strings.Repeat("c", 5000))), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	var city string
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT _geo_city FROM events WHERE project_id = ?", project.ID).Scan(&city))
	assert.Len(t, city, 128)
}

// Anyone can send these headers to a proxy that does not remove them.
func TestIntake_LocationHeadersAreIgnoredByDefault(t *testing.T) {
	proxies, err := middleware.ParseCIDRs("192.0.2.0/24")
	require.NoError(t, err)
	deps := setupDeps(t, func(c *config.Config) { c.TrustedProxies = proxies })
	project := createTestProject(t, deps, "Test Project")
	requireStatus(t, send(t, deps, http.MethodPost, "/track", `{"event_type":"x","origin":"client"}`,
		withKey(project.PublicKey), withHeader("CF-IPCity", "Forged"), withHeader("CF-IPCountry", "XX")), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	var city, country, source string
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT _geo_city, _geo_country, _geo_source FROM events WHERE project_id = ?", project.ID).Scan(&city, &country, &source))
	assert.Empty(t, city+country+source)
}

// Visitors still have their own limits, but nothing of their address is kept.
func TestIntake_AddressCanBeDropped(t *testing.T) {
	proxies, err := middleware.ParseCIDRs("192.0.2.0/24")
	require.NoError(t, err)
	deps := setupDeps(t, func(c *config.Config) { c.TrustedProxies = proxies })
	project := createTestProject(t, deps, "Test Project")
	setPolicy(t, deps, project.ID, `{"ip_anonymization":"drop","ip_rate_per_minute":1}`)
	track := func(address string) int {
		return send(t, deps, http.MethodPost, "/track", `{"event_type":"x","origin":"client"}`,
			withKey(project.PublicKey), withHeader("X-Forwarded-For", address)).Code
	}
	assert.Equal(t, http.StatusOK, track("198.51.100.1"))
	assert.Equal(t, http.StatusTooManyRequests, track("198.51.100.1"))
	assert.Equal(t, http.StatusOK, track("198.51.100.2"))
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	var events, kept uint64
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT count(), countIf(_ip != '') FROM events WHERE project_id = ?", project.ID).Scan(&events, &kept))
	assert.Equal(t, uint64(2), events)
	assert.Zero(t, kept)
}

func TestServer_RefusesLargeHeaders(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	limits := app.NewServer(http.NotFoundHandler())
	server.Config = limits
	server.Start()
	defer server.Close()
	for size, want := range map[int]int{16 << 10: http.StatusNotFound, 64 << 10: http.StatusRequestHeaderFieldsTooLarge} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
		require.NoError(t, err)
		req.Header.Set("User-Agent", strings.Repeat("a", size))
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		assert.Equal(t, want, res.StatusCode, "%d bytes", size)
	}
}

// 350,000 empty events fit in 1 MB of JSON and took 120 MB to read.
func TestTrack_TooManyEventsCostLittle(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	body := `{"events":[` + strings.TrimSuffix(strings.Repeat("{},", 349_000), ",") + `]}`
	require.True(t, json.Valid([]byte(body)))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	rec := track(t, deps, project.PublicKey, body)
	runtime.ReadMemStats(&after)
	requireStatus(t, rec, http.StatusBadRequest)
	assert.Contains(t, rec.Body.String(), "batch too large")
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(16<<20))
}

// The server reads on for a while after it refused a body. A sender that stops
// there used to keep its connection for ever.
func TestTrack_StalledBodyLosesItsConnection(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	setPolicy(t, deps, "", `{"max_request_bytes": 100000}`)
	server := httptest.NewUnstartedServer(nil)
	server.Config = app.NewServer(deps)
	server.Start()
	defer server.Close()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	// Its length is not announced, and the last chunk never ends.
	_, err = fmt.Fprintf(conn, "POST /track HTTP/1.1\r\nHost: x\r\nX-API-Key: %s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s",
		project.PublicKey, 200_000, strings.Repeat(" ", 100_001))
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	answer, err := io.ReadAll(conn)
	require.NoError(t, err, "the server closes the connection")
	assert.Contains(t, string(answer), "413 ")
}
