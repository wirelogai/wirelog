package tests

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type storedProfile struct {
	FirstSeen time.Time
	LastSeen  time.Time
	Text      map[string]string
	Email     string
	Protected []string
}

func readProfile(t *testing.T, deps *testDeps, projectID, userID string) storedProfile {
	t.Helper()
	var p storedProfile
	require.NoError(t, deps.CH.QueryRow(t.Context(), `
		SELECT email, user_properties, user_properties_protected, first_seen, last_seen
		FROM user_profiles FINAL WHERE project_id = ? AND user_id = ?`, projectID, userID).
		Scan(&p.Email, &p.Text, &p.Protected, &p.FirstSeen, &p.LastSeen))
	return p
}

func identify(t *testing.T, h http.Handler, key, body string) int {
	t.Helper()
	return send(t, h, http.MethodPost, "/identify", body, withKey(key)).Code
}

// Every visitor of a website has its public key.
func TestIdentify_PublicKeyLeavesServerPropertiesAlone(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	token := createTestToken(t, deps, project, "track")
	require.Equal(t, http.StatusOK, identify(t, deps, project.SecretKey,
		`{"user_id":"u","user_properties":{"email":"a@example.com","plan":"pro","mrr":900,"tmp":1}}`))
	require.Equal(t, http.StatusOK, identify(t, deps, token, `{"user_id":"u","user_property_ops":{"$add":{"logins":1},"$set_once":{"source":"ad"}}}`))
	require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"u","user_properties":{"theme":"dark","color":"red"}}`))
	server := map[string]string{"email": "a@example.com", "plan": "pro", "mrr": "900", "logins": "1", "source": "ad", "tmp": "1", "theme": "dark", "color": "red"}
	require.Equal(t, server, readProfile(t, deps, project.ID, "u").Text)

	for _, attack := range []string{
		`{"user_id":"u","user_properties":{"email":"x@evil.example","plan":null}}`,
		`{"user_id":"u","user_property_ops":{"$set":{"plan":"free"},"$set_once":{"plan":"free"},"$add":{"mrr":-900,"logins":5},"$unset":["mrr","email","source"]}}`,
	} {
		require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, attack))
	}
	requireStatus(t, track(t, deps, project.PublicKey, `{"event_type":"x","user_id":"u","user_properties":{"plan":"free","theme":"light"}}`), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	profile := readProfile(t, deps, project.ID, "u")
	server["theme"] = "light"
	assert.Equal(t, server, profile.Text)
	assert.Equal(t, "a@example.com", profile.Email)
	assert.Equal(t, []string{"email", "logins", "mrr", "plan", "source", "tmp"}, profile.Protected)

	// The site's server takes over a visitor's property, and gives one up.
	requireStatus(t, track(t, deps, project.SecretKey, `{"event_type":"x","user_id":"u","user_properties":{"theme":"blue"}}`), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))
	require.Equal(t, http.StatusOK, identify(t, deps, project.SecretKey, `{"user_id":"u","user_property_ops":{"$unset":["tmp"]}}`))
	require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"u","user_properties":{"theme":"red","tmp":"mine","color":"green"}}`))
	profile = readProfile(t, deps, project.ID, "u")
	assert.Equal(t, "blue", profile.Text["theme"])
	assert.Equal(t, "mine", profile.Text["tmp"])
	assert.Equal(t, "green", profile.Text["color"])
}

func TestTrack_MergesIntoTheProfile(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"u","user_properties":{"email":"a@example.com","plan":"pro"}}`))
	before := readProfile(t, deps, project.ID, "u")
	at := func(d time.Duration) string {
		return time.Now().Add(d).UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	early := at(-48 * time.Hour)
	for _, event := range []string{
		`{"event_type":"x","user_id":"u","time":"` + early + `","user_properties":{"a":1}}`,
		`{"event_type":"x","user_id":"u","time":"` + at(-24*time.Hour) + `","user_properties":{"a":2,"b":true}}`,
		`{"event_type":"x","user_id":"new","user_properties":{"n":null}}`,
	} {
		requireStatus(t, track(t, deps, project.PublicKey, event), http.StatusOK)
	}
	time.Sleep(2 * time.Millisecond)
	// This one is stored first although it came last, so its value stays.
	require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"u","user_properties":{"b":"identified"}}`))
	require.NoError(t, deps.Buffer.Flush(t.Context()))

	after := readProfile(t, deps, project.ID, "u")
	assert.Equal(t, map[string]string{"email": "a@example.com", "plan": "pro", "a": "2", "b": "identified"}, after.Text)
	assert.Equal(t, "a@example.com", after.Email)
	assert.Equal(t, early, after.FirstSeen.Format(time.RFC3339), "moves back")
	assert.False(t, after.LastSeen.Before(before.LastSeen), "never moves back")
	assert.Equal(t, map[string]string{"n": "null"}, readProfile(t, deps, project.ID, "new").Text)
}

func TestIdentify_Limits(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	setPolicy(t, deps, project.ID, `{"max_user_props_count":3}`)
	for body, want := range map[string]int{
		`{"user_id":"a","user_property_ops":{"$add":{"a":1,"b":1,"c":1}}}`:                                    http.StatusOK,
		`{"user_id":"a","user_property_ops":{"$add":{"a":1,"b":1,"c":1,"d":1}}}`:                              http.StatusBadRequest,
		`{"user_id":"a","user_property_ops":{"$unset":["a","b","c","d"]}}`:                                    http.StatusBadRequest,
		`{"user_id":"a","user_properties":{"a":1,"b":1},"user_property_ops":{"$set":{"c":1},"$unset":["d"]}}`: http.StatusBadRequest,
	} {
		assert.Equal(t, want, identify(t, deps, project.PublicKey, body), body)
	}

	// Numbers have to stay numbers.
	require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"n","user_properties":{"a":"NaN","b":"Infinity"},"user_property_ops":{"$add":{"a":1}}}`))
	require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"n","user_property_ops":{"$add":{"b":1.5e308}}}`))
	rec := send(t, deps, http.MethodPost, "/identify", `{"user_id":"n","user_property_ops":{"$add":{"b":1.5e308},"$set":{"c":1}}}`, withKey(project.PublicKey))
	requireStatus(t, rec, http.StatusBadRequest)
	assert.Contains(t, rec.Body.String(), "too large")
	kept := readProfile(t, deps, project.ID, "n").Text
	assert.Equal(t, "1", kept["a"])
	assert.NotContains(t, kept, "c", "a refused request changes nothing")

	// A profile has a size, which visitors cannot use up for the site's server.
	statuses := map[int]int{}
	for i := range 20 {
		body := `{"user_id":"big","user_properties":{"p` + strconv.Itoa(i) + `":"` + strings.Repeat("x", 8000) + `"}}`
		statuses[identify(t, deps, project.PublicKey, body)]++
	}
	assert.Equal(t, map[int]int{http.StatusOK: 8, http.StatusBadRequest: 12}, statuses)
	assert.Equal(t, http.StatusOK, identify(t, deps, project.SecretKey, `{"user_id":"big","user_properties":{"plan":"`+strings.Repeat("x", 8000)+`"}}`))
	assert.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"big","user_property_ops":{"$unset":["p1"]}}`))
}

func TestIdentify_SimultaneousChangesAllCount(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	var wg sync.WaitGroup
	const callers, each = 10, 5
	for i := range callers {
		wg.Go(func() {
			for j := range each {
				key := strconv.Itoa(i) + "-" + strconv.Itoa(j)
				assert.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"u","user_property_ops":{"$add":{"n":1},"$set":{"`+key+`":1}}}`))
				track(t, deps, project.PublicKey, `{"event_type":"x","user_id":"u","user_properties":{"event-`+key+`":1}}`)
				assert.NoError(t, deps.Buffer.Flush(t.Context()))
			}
		})
	}
	wg.Wait()
	profile := readProfile(t, deps, project.ID, "u").Text
	assert.Equal(t, strconv.Itoa(callers*each), profile["n"])
	assert.Len(t, profile, 1+2*callers*each)
}

// A profile read before an erasure must not be written after it.
func TestErasure_WhileTheUserIsActive(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	for round := range 10 {
		user := "u" + strconv.Itoa(round)
		require.Equal(t, http.StatusOK, identify(t, deps, project.SecretKey, `{"user_id":"`+user+`","user_properties":{"email":"old@example.com"}}`))
		requireStatus(t, track(t, deps, project.PublicKey, `{"event_type":"old","user_id":"`+user+`"}`), http.StatusOK)
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for range 4 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
						identify(t, deps, project.PublicKey, `{"user_id":"`+user+`","user_properties":{"new":1}}`)
					}
				}
			})
		}
		time.Sleep(20 * time.Millisecond)
		requireStatus(t, send(t, deps, http.MethodDelete, "/api/gdpr/users/"+user, "", withKey(project.SecretKey)), http.StatusOK)
		close(stop)
		wg.Wait()
		var old uint64
		require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT count() FROM user_profiles WHERE project_id = ? AND user_id = ? AND mapContains(user_properties, 'email')",
			project.ID, user).Scan(&old))
		require.Zero(t, old, "round %d", round)
		requireUserStored(t, deps, project.ID, user, 0, "events", "events_by_user")
	}
}

// The first attempt fails halfway, and the user comes back before the next one.
func TestErasure_RetryKeepsWhatAReturningUserDid(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	restoreUser(t, deps, project.ID, "u")
	erased := time.Now().UTC().Add(-time.Second)
	_, err := deps.DB.ExecContext(t.Context(), `
		INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at) VALUES ('1', $1, 'erasure', 'u', $2)
	`, project.ID, erased.UnixMilli())
	require.NoError(t, err)
	// Received before the erasure, but still in memory.
	require.NoError(t, deps.Buffer.Push(service.EnrichedEvent{
		ProjectID: project.ID, InsertID: "late", EventType: "late", UserID: "u", Time: erased, ReceivedAt: erased.Add(-time.Second),
	}))
	require.Equal(t, http.StatusOK, identify(t, deps, project.PublicKey, `{"user_id":"u","device_id":"phone","user_properties":{"back":1}}`))
	requireStatus(t, track(t, deps, project.PublicKey, `{"event_type":"back","user_id":"u"}`), http.StatusOK)
	require.NoError(t, deps.Buffer.Flush(t.Context()))

	deps.Retention.Sweep(t.Context())
	var types []string
	require.NoError(t, deps.CH.QueryRow(t.Context(), "SELECT groupArray(event_type) FROM events WHERE project_id = ?", project.ID).Scan(&types))
	assert.Equal(t, []string{"back"}, types)
	assert.Equal(t, map[string]string{"back": "1"}, readProfile(t, deps, project.ID, "u").Text)
	requireUserStored(t, deps, project.ID, "u", 1, "device_user_map")
}
