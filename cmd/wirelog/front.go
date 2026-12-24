package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"sync/atomic"
)

// phase is what /readyz reports.
type phase string

const (
	phaseStarting  phase = "starting"
	phaseRestoring phase = "restoring"
	phaseReady     phase = "ready"
	phaseStopping  phase = "stopping"
)

// retryAfter is in seconds.
const retryAfter = "5"

// front answers from the first moment. Until the application is ready it says
// so, and only then passes requests on.
type front struct {
	phase atomic.Value
	app   atomic.Pointer[http.Handler]
}

type reply struct {
	Error string `json:"error,omitempty"`
}

func newFront() *front {
	f := &front{}
	f.phase.Store(phaseStarting)
	return f
}

func (f *front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	app, now := f.app.Load(), f.current()
	if now == phaseReady && app != nil {
		(*app).ServeHTTP(w, r)
		return
	}
	switch r.URL.Path {
	case "/healthz":
		writeText(w, http.StatusOK, "ok")
	case "/readyz":
		w.Header().Set("Retry-After", retryAfter)
		writeText(w, http.StatusServiceUnavailable, "not ready: "+string(now))
	default:
		w.Header().Set("Retry-After", retryAfter)
		writeJSON(w, http.StatusServiceUnavailable, reply{Error: "WireLog is " + string(now)})
	}
}

func (f *front) current() phase {
	p, ok := f.phase.Load().(phase)
	if !ok {
		return phaseStarting
	}
	return p
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	err := json.NewEncoder(w).Encode(value)
	if err != nil {
		log.Printf("write response: %v", err)
	}
}

func writeText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, err := io.WriteString(w, text)
	if err != nil {
		log.Printf("write response: %v", err)
	}
}
