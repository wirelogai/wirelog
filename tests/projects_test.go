package tests

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type projectBody struct {
	SecretKey *string `json:"secret_key"`
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	PublicKey string  `json:"public_key"`
	CreatedAt string  `json:"created_at"`
}

// projectAPIs are the two ways to manage projects. They share handlers.
func projectAPIs(t *testing.T, deps *testDeps) map[string]projectAPI {
	t.Helper()
	return map[string]projectAPI{
		"web UI":    {path: "/api/projects", auth: deps.asAdmin},
		"admin key": {path: "/api/admin/projects", auth: withKey(createAdminKey(t, deps))},
	}
}

type projectAPI struct {
	auth requestOption
	path string
}

func TestProjectAPI_Lifecycle(t *testing.T) {
	deps := setupDeps(t)
	for name, api := range projectAPIs(t, deps) {
		t.Run(name, func(t *testing.T) {
			other := createTestProject(t, deps, "Other "+name)
			created := decodeBody[projectBody](t, send(t, deps, http.MethodPost, api.path, `{"name":" Lifecycle Test "}`, api.auth), http.StatusCreated)
			assert.Equal(t, "Lifecycle Test", created.Name)
			assert.NotEmpty(t, created.CreatedAt)
			require.NotNil(t, created.SecretKey)
			secretKey := *created.SecretKey

			// Reads never return the secret key.
			got := decodeBody[projectBody](t, send(t, deps, http.MethodGet, api.path+"/"+created.ID, "", api.auth), http.StatusOK)
			assert.Nil(t, got.SecretKey)
			created.SecretKey = nil
			assert.Equal(t, created, got)
			list := send(t, deps, http.MethodGet, api.path, "", api.auth)
			assert.Contains(t, decodeBody[[]projectBody](t, list, http.StatusOK), created)
			assert.NotContains(t, list.Body.String(), "secret_key")

			for i := range 10 {
				body := fmt.Sprintf(`{"event_type":"action","user_id":"u_%d","event_properties":{"step":"%d"}}`, i, i)
				requireStatus(t, track(t, deps, created.PublicKey, body), http.StatusOK)
			}
			require.NoError(t, deps.Buffer.Flush(t.Context()))
			count := execQuery(t, deps, secretKey, "action | last 1h | count")
			assert.InDelta(t, 10, countFromResult(t, &count), 0)
			assert.Len(t, execQuery(t, deps, secretKey, "action | last 1h | list").Rows, 10)

			rotated := decodeBody[projectBody](t, send(t, deps, http.MethodPost, api.path+"/"+created.ID+"/rotate-secret-key", "", api.auth), http.StatusOK)
			assert.Equal(t, created.PublicKey, rotated.PublicKey, "public key must not change")
			require.NotNil(t, rotated.SecretKey)
			assert.NotEqual(t, secretKey, *rotated.SecretKey, "secret key must change")
			requireStatus(t, query(t, deps, secretKey, "action | count", "json"), http.StatusUnauthorized)
			requireStatus(t, query(t, deps, *rotated.SecretKey, "action | count", "json"), http.StatusOK)
			requireStatus(t, track(t, deps, created.PublicKey, pageViewBody), http.StatusOK)

			newPublic := decodeBody[projectBody](t, send(t, deps, http.MethodPost, api.path+"/"+created.ID+"/rotate-public-key", "", api.auth), http.StatusOK)
			assert.Nil(t, newPublic.SecretKey)
			assert.True(t, strings.HasPrefix(newPublic.PublicKey, "pk_"))
			requireStatus(t, track(t, deps, created.PublicKey, pageViewBody), http.StatusUnauthorized)
			requireStatus(t, track(t, deps, newPublic.PublicKey, pageViewBody), http.StatusOK)
			requireStatus(t, query(t, deps, *rotated.SecretKey, "action | count", "json"), http.StatusOK)
			requireStatus(t, send(t, deps, http.MethodPost, api.path+"/none/rotate-public-key", "", api.auth), http.StatusNotFound)
			requireStatus(t, query(t, deps, other.SecretKey, "* | count", "json"), http.StatusOK)
		})
	}
}

func TestProjectAPI_Validation(t *testing.T) {
	deps := setupDeps(t)
	for name, api := range projectAPIs(t, deps) {
		t.Run(name, func(t *testing.T) {
			for _, body := range []string{`{}`, `{"name":"  "}`, `{"name":"` + strings.Repeat("a", 101) + `"}`, `not json`} {
				requireStatus(t, send(t, deps, http.MethodPost, api.path, body, api.auth), http.StatusBadRequest)
			}
			for _, id := range []string{"not-a-uuid", "00000000-0000-0000-0000-000000000000"} {
				requireStatus(t, send(t, deps, http.MethodGet, api.path+"/"+id, "", api.auth), http.StatusNotFound)
				requireStatus(t, send(t, deps, http.MethodGet, api.path+"/"+id+"/usage", "", api.auth), http.StatusNotFound)
				requireStatus(t, send(t, deps, http.MethodPost, api.path+"/"+id+"/rotate-secret-key", "", api.auth), http.StatusNotFound)
				requireStatus(t, send(t, deps, http.MethodDelete, api.path+"/"+id, `{"project_name":"x","project_name_confirm":"x"}`, api.auth), http.StatusNotFound)
			}
			assert.Equal(t, "[]\n", send(t, deps, http.MethodGet, api.path, "", api.auth).Body.String())
		})
	}
}

func TestProjectAPI_DeleteRemovesOnlyThatProjectsData(t *testing.T) {
	deps := setupDeps(t)
	for name, api := range projectAPIs(t, deps) {
		t.Run(name, func(t *testing.T) {
			gone, kept := createTestProject(t, deps, "Delete Me"), createTestProject(t, deps, "Keep Me")
			goneToken := createTestToken(t, deps, gone, "track")
			createTestToken(t, deps, kept, "track")
			insertTestEvents(t, deps, gone.ID, 4, "delete_me")
			insertTestEvents(t, deps, kept.ID, 3, "keep_me")
			for _, p := range []*testProject{gone, kept} {
				insertTestChoiceExposure(t, deps, p.ID, "exposure", "user", time.Now())
				setPolicy(t, deps, p.ID, `{"retention_days": 7}`)
				require.NoError(t, deps.Usage.AddQuery(t.Context(), p.ID))
				require.NoError(t, deps.Erasures.RecordExport(t.Context(), p.ID, "someone"))
				syncDashboard(t, deps, p.SecretKey, "focus", testDashboardYAML, "", http.StatusOK)
			}
			// Still in memory when the project goes.
			requireStatus(t, track(t, deps, gone.PublicKey, pageViewBody), http.StatusOK)

			path := api.path + "/" + gone.ID
			for _, body := range []string{
				``,
				`{"project_name":"Delete Me"}`,
				`{"project_name":"Delete Me","project_name_confirm":"wrong-name"}`,
			} {
				requireStatus(t, send(t, deps, http.MethodDelete, path, body, api.auth), http.StatusBadRequest)
			}
			requireStored(t, deps, gone.ID, 4, "events", "events_by_user")

			requireStatus(t, send(t, deps, http.MethodDelete, path, `{"project_name":"Delete Me","project_name_confirm":"Delete Me"}`, api.auth), http.StatusNoContent)

			require.NoError(t, deps.Buffer.Flush(t.Context()))
			requireStored(t, deps, gone.ID, 0, "events", "events_by_user", "sessions_agg", "choice_exposures")
			requireStored(t, deps, kept.ID, 3, "events", "events_by_user")
			requireStored(t, deps, kept.ID, 1, "sessions_agg", "choice_exposures")
			for _, table := range []string{"projects", "access_tokens", "usage_daily", "policies", "dashboards"} {
				assert.Zero(t, countRows(t, deps, table, gone.ID), "%s of the deleted project", table)
				assert.Equal(t, 1, countRows(t, deps, table, kept.ID), "%s of the other project", table)
			}
			// Restoring an old backup must be able to repeat erasures of a deleted project.
			assert.Equal(t, 1, countRows(t, deps, "gdpr_audit_log", gone.ID))

			requireStatus(t, send(t, deps, http.MethodGet, path, "", api.auth), http.StatusNotFound)
			requireStatus(t, send(t, deps, http.MethodGet, api.path+"/"+kept.ID, "", api.auth), http.StatusOK)
			requireStatus(t, track(t, deps, gone.PublicKey, pageViewBody), http.StatusUnauthorized)
			requireStatus(t, track(t, deps, goneToken, pageViewBody), http.StatusUnauthorized)
			requireStatus(t, query(t, deps, gone.SecretKey, "* | count", "json"), http.StatusUnauthorized)
			requireStatus(t, query(t, deps, kept.SecretKey, "* | count", "json"), http.StatusOK)
		})
	}
}

func TestAdminKey_CreateAndRotate(t *testing.T) {
	deps := setupDeps(t)
	rotate := func() string {
		body := decodeBody[map[string]string](t, send(t, deps, http.MethodPost, "/api/instance/admin-key", "", deps.asAdmin), http.StatusOK)
		require.True(t, strings.HasPrefix(body["admin_key"], "ak_"))
		return body["admin_key"]
	}
	requireStatus(t, send(t, deps, http.MethodGet, "/api/admin/projects", "", withKey("ak_")), http.StatusUnauthorized)

	first := rotate()
	requireStatus(t, send(t, deps, http.MethodGet, "/api/admin/projects", "", withKey(first)), http.StatusOK)
	second := rotate()
	assert.NotEqual(t, first, second)
	requireStatus(t, send(t, deps, http.MethodGet, "/api/admin/projects", "", withKey(first)), http.StatusUnauthorized)
	requireStatus(t, send(t, deps, http.MethodGet, "/api/admin/projects", "", withKey(second)), http.StatusOK)

	// It manages projects; it does not sign in to the web UI's API.
	requireStatus(t, send(t, deps, http.MethodPost, "/api/instance/admin-key", "", withKey(second)), http.StatusUnauthorized)
}

func TestTokenAPI(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	path := "/api/projects/" + project.ID + "/tokens"
	type tokenBody struct {
		ID     string   `json:"id"`
		Name   string   `json:"name"`
		Token  string   `json:"token"`
		Scopes []string `json:"scopes"`
	}

	created := decodeBody[tokenBody](t, send(t, deps, http.MethodPost, path, `{"name":"My Token","scopes":["track","query"],"expires_in":"720h"}`, deps.asAdmin), http.StatusCreated)
	requireStatus(t, track(t, deps, created.Token, pageViewBody), http.StatusOK)

	list := send(t, deps, http.MethodGet, path, "", deps.asAdmin)
	tokens := decodeBody[[]tokenBody](t, list, http.StatusOK)
	require.Len(t, tokens, 1)
	assert.Equal(t, tokenBody{ID: created.ID, Name: "My Token", Scopes: []string{"track", "query"}}, tokens[0])
	assert.NotContains(t, list.Body.String(), created.Token)

	for _, body := range []string{
		`not json`,
		`{"name":"","scopes":["track"]}`,
		`{"name":"x"}`,
		`{"name":"x","scopes":["everything"]}`,
		`{"name":"x","scopes":["track"],"expires_in":"-1h"}`,
		`{"name":"x","scopes":["track"],"expires_in":"soon"}`,
	} {
		requireStatus(t, send(t, deps, http.MethodPost, path, body, deps.asAdmin), http.StatusBadRequest)
	}

	// A token cannot be revoked through another project.
	requireStatus(t, send(t, deps, http.MethodDelete, "/api/projects/"+other.ID+"/tokens/"+created.ID, "", deps.asAdmin), http.StatusNotFound)
	requireStatus(t, track(t, deps, created.Token, pageViewBody), http.StatusOK)
	requireStatus(t, send(t, deps, http.MethodDelete, path+"/"+created.ID, "", deps.asAdmin), http.StatusNoContent)
	requireStatus(t, track(t, deps, created.Token, pageViewBody), http.StatusUnauthorized)
	requireStatus(t, send(t, deps, http.MethodDelete, path+"/"+created.ID, "", deps.asAdmin), http.StatusNotFound)
}

// A request that is still sending its body when the project is deleted.
func TestProjectAPI_DeleteOutlastsRequestsUnderWay(t *testing.T) {
	deps := setupDeps(t)
	admin := withKey(createAdminKey(t, deps))
	for path, body := range map[string]string{
		"/track":    `{"event_type":"late","user_id":"u","device_id":"d","session_id":"s","user_properties":{"plan":"pro"}}`,
		"/identify": `{"user_id":"u","device_id":"d","user_properties":{"plan":"pro"}}`,
	} {
		project := createTestProject(t, deps, "Test Project")
		reader, writer := io.Pipe()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, reader)
		req.Header.Set("X-Api-Key", project.PublicKey)
		rec, done := httptest.NewRecorder(), make(chan struct{})
		go func() {
			defer close(done)
			deps.ServeHTTP(rec, req)
		}()
		_, err := io.WriteString(writer, body[:1]) // returns once the handler reads, after the key was checked
		require.NoError(t, err)
		requireStatus(t, send(t, deps, http.MethodDelete, "/api/admin/projects/"+project.ID,
			`{"project_name":"Test Project","project_name_confirm":"Test Project"}`, admin), http.StatusNoContent)
		_, err = io.WriteString(writer, body[1:])
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		<-done

		require.NoError(t, deps.Buffer.Flush(t.Context()))
		requireStored(t, deps, project.ID, 0, append(userTables(), "sessions_agg")...)
	}
}
