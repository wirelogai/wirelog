package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckReady_OK(t *testing.T) {
	port, shutdown := startReadyzServer(t, http.StatusOK)
	defer shutdown()

	err := checkReady(port)
	require.NoError(t, err)
}

func TestCheckReady_Non2xx(t *testing.T) {
	port, shutdown := startReadyzServer(t, http.StatusServiceUnavailable)
	defer shutdown()

	err := checkReady(port)
	require.Error(t, err)
	assert.ErrorIs(t, err, errNotReady)
}

func TestCheckReady_RequestError(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	closeErr := ln.Close()
	require.NoError(t, closeErr)

	healthErr := checkReady(port)
	require.Error(t, healthErr)
	assert.NotErrorIs(t, healthErr, errNotReady)
}

func startReadyzServer(t *testing.T, status int) (port string, shutdown func()) {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	})

	server := &http.Server{
		Handler: mux,
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	go func() {
		serveErr := server.Serve(ln)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			t.Errorf("serve: %v", serveErr)
		}
	}()

	port = strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	shutdown = func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		shutdownErr := server.Shutdown(ctx)
		require.NoError(t, shutdownErr)
	}
	return port, shutdown
}
