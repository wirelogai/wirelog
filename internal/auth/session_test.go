package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPassword = "correct horse battery"

type neverEnded struct{}

func (neverEnded) EndSession(context.Context, string, time.Time) error { return nil }

func (neverEnded) SessionEnded(context.Context, string) (bool, error) { return false, nil }

func requestWith(t *testing.T, value string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: value})
	return req
}

func startSession(t *testing.T, a *Admin, secure bool) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	a.StartSession(rec, secure)
	cookies := rec.Result().Cookies()
	require.Len(t, cookies, 2)
	require.Equal(t, KnownCookieName, cookies[1].Name)
	return cookies[0]
}

func TestPasswordValid(t *testing.T) {
	a := NewAdmin([]byte("key"), testPassword, neverEnded{})
	assert.True(t, a.PasswordValid(testPassword))
	assert.False(t, a.PasswordValid(testPassword+" "))
	assert.False(t, a.PasswordValid(""))
}

func TestSessionCookieAttributes(t *testing.T) {
	a := NewAdmin([]byte("key"), testPassword, neverEnded{})
	cookie := startSession(t, a, true)
	assert.True(t, cookie.HttpOnly)
	assert.True(t, cookie.Secure)
	assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
	assert.False(t, startSession(t, a, false).Secure)
	assert.True(t, a.SignedIn(requestWith(t, cookie.Value)))
}

func TestSessionEndsWithPasswordOrKeyChange(t *testing.T) {
	value := startSession(t, NewAdmin([]byte("key"), testPassword, neverEnded{}), false).Value
	assert.True(t, NewAdmin([]byte("key"), testPassword, neverEnded{}).SignedIn(requestWith(t, value)), "survives a restart")
	assert.False(t, NewAdmin([]byte("key"), "another password", neverEnded{}).SignedIn(requestWith(t, value)))
	assert.False(t, NewAdmin([]byte("other"), testPassword, neverEnded{}).SignedIn(requestWith(t, value)))
}

func TestSessionRejectsForgedAndExpired(t *testing.T) {
	a := NewAdmin([]byte("key"), testPassword, neverEnded{})
	future := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	past := strconv.FormatInt(time.Now().Add(-time.Second).Unix(), 10)
	for _, value := range []string{
		"", ".", future, future + ".", "id." + future + ".00", "id." + past + "." + a.signature(CookieName, "id."+past),
		"id." + future + "." + a.signature(KnownCookieName, "id."+future), // the other cookie is no session
	} {
		assert.False(t, a.SignedIn(requestWith(t, value)), value)
	}
	assert.True(t, a.SignedIn(requestWith(t, "id."+future+"."+a.signature(CookieName, "id."+future))))
	assert.False(t, a.SignedIn(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)))
}
