package tests

import (
	"net/http"
	"strings"
	"testing"

	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type projectKeyBody struct {
	LastUsedAt *string `json:"last_used_at"`
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	KeyHint    string  `json:"key_hint"`
	Key        string  `json:"key"`
}

func TestProjectKeys_CreateUseAndRevoke(t *testing.T) {
	deps := setupDeps(t)
	project, other := createTestProject(t, deps, "Test Project"), createTestProject(t, deps, "Other")
	path := "/api/projects/" + project.ID + "/keys"
	create := func(body string) projectKeyBody {
		return decodeBody[projectKeyBody](t, send(t, deps, http.MethodPost, path, body, deps.asAdmin), http.StatusCreated)
	}
	requireTrack := func(key string, want int) {
		t.Helper()
		requireStatus(t, track(t, deps, key, pageViewBody), want)
	}
	requireQuery := func(key string, want int) {
		t.Helper()
		requireStatus(t, query(t, deps, key, "* | count", "json"), want)
	}

	public := create(`{"name":"iOS app","kind":"public"}`)
	assert.True(t, strings.HasPrefix(public.Key, "pk_"))
	assert.Equal(t, public.Key, public.KeyHint)
	assert.Equal(t, "iOS app", public.Name)
	secret := create(`{"name":"Backend","kind":"secret"}`)
	assert.True(t, strings.HasPrefix(secret.Key, "sk_"))
	assert.NotEqual(t, secret.Key, secret.KeyHint)
	assert.True(t, strings.HasPrefix(secret.Key, secret.KeyHint))

	// Additional keys carry the same scopes as the defaults; defaults keep working.
	requireTrack(public.Key, http.StatusOK)
	requireTrack(secret.Key, http.StatusOK)
	requireTrack(project.PublicKey, http.StatusOK)
	requireQuery(secret.Key, http.StatusOK)
	requireQuery(public.Key, http.StatusForbidden)
	requireQuery(project.SecretKey, http.StatusOK)

	list := send(t, deps, http.MethodGet, path, "", deps.asAdmin)
	keys := decodeBody[[]projectKeyBody](t, list, http.StatusOK)
	require.Len(t, keys, 2)
	assert.NotContains(t, list.Body.String(), secret.Key)
	for _, k := range keys {
		assert.Empty(t, k.Key)
		assert.NotNil(t, k.LastUsedAt, "last_used_at is recorded on first use")
	}

	// A key from this project cannot be revoked through another project.
	revoke := func(path string, want int) {
		t.Helper()
		requireStatus(t, send(t, deps, http.MethodDelete, path, "", deps.asAdmin), want)
	}
	revoke("/api/projects/"+other.ID+"/keys/"+secret.ID, http.StatusNotFound)
	requireQuery(secret.Key, http.StatusOK)
	revoke(path+"/"+secret.ID, http.StatusNoContent)
	requireQuery(secret.Key, http.StatusUnauthorized)
	requireTrack(public.Key, http.StatusOK)
	revoke(path+"/"+secret.ID, http.StatusNotFound)
	revoke(path+"/not-a-uuid", http.StatusNotFound)
	revoke(path+"/"+public.ID, http.StatusNoContent)
	requireTrack(public.Key, http.StatusUnauthorized)
	requireTrack(project.PublicKey, http.StatusOK)
}

func TestProjectKeys_Validation(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	path := "/api/projects/" + project.ID + "/keys"
	for _, body := range []string{
		`{"name":"x","kind":"admin"}`,
		`{"name":"   ","kind":"public"}`,
		`{"name":"` + strings.Repeat("a", 101) + `","kind":"public"}`,
		`not json`,
	} {
		requireStatus(t, send(t, deps, http.MethodPost, path, body, deps.asAdmin), http.StatusBadRequest)
	}
	for range service.MaxProjectKeys {
		requireStatus(t, send(t, deps, http.MethodPost, path, `{"name":"k","kind":"public"}`, deps.asAdmin), http.StatusCreated)
	}
	requireStatus(t, send(t, deps, http.MethodPost, path, `{"name":"one too many","kind":"public"}`, deps.asAdmin), http.StatusForbidden)
}
