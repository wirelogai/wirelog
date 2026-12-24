package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"wirelog/internal/backup"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFrontHoldsRequestsUntilReady(t *testing.T) {
	f := newFront()
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))
		return w
	}
	assert.Equal(t, "ok", get("/healthz").Body.String())
	assert.Equal(t, "not ready: starting", get("/readyz").Body.String())
	for _, path := range []string{"/readyz", "/track"} {
		w := get(path)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.NotEmpty(t, w.Header().Get("Retry-After"))
	}

	var app http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	f.app.Store(&app)
	assert.Equal(t, http.StatusServiceUnavailable, get("/track").Code)
	f.phase.Store(phaseReady)
	assert.Equal(t, http.StatusTeapot, get("/track").Code)
	assert.Equal(t, http.StatusTeapot, get("/readyz").Code, "the application knows best whether it is ready")
	f.phase.Store(phaseStopping)
	assert.Equal(t, http.StatusServiceUnavailable, get("/track").Code)
	assert.Equal(t, http.StatusServiceUnavailable, get("/readyz").Code)
}

func TestStopCauses(t *testing.T) {
	signals, signal := context.WithCancel(t.Context())
	work, fail := context.WithCancelCause(signals)
	fail(backup.ErrLeaseLost)
	require.ErrorIs(t, stopCause(work, signals), backup.ErrLeaseLost)
	require.ErrorIs(t, preferCause(work, errors.New("echo")), backup.ErrLeaseLost)
	signal()
	require.NoError(t, stopCause(work, signals), "a requested stop is not a failure")
	require.NoError(t, ignoreStop(signals, errors.New("echo")))
}
