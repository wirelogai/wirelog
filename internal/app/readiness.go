package app

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"wirelog/internal/backup"
)

const (
	readyTimeout = 2 * time.Second
	// ingestFailureGrace is how long event flushes may keep failing before
	// /readyz reports the instance unhealthy. Short ClickHouse restarts stay green.
	ingestFailureGrace = time.Minute
)

// readyResponse answers those who ask for JSON. Everyone else gets one line of
// text, which released versions of the CLI compare with "ready".
type readyResponse struct {
	Backup *readyBackup `json:"backup,omitempty"`
	Status string       `json:"status"`
	// Problem is one word, because anyone may ask.
	Problem string `json:"problem,omitempty"`
	// Warning is "disk" while the disk is so full that events are refused.
	// Queries still work, so the server stays ready.
	Warning string `json:"warning,omitempty"`
}

// readyBackup leaves out error texts and the bucket for the same reason.
type readyBackup struct {
	LastSuccess time.Time    `json:"last_success,omitzero"`
	State       backup.State `json:"state"`
	Running     bool         `json:"running"`
}

func (a *App) ready(backups Backups, ingestReady func() error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		out := readyResponse{Status: "ready", Problem: a.readinessProblem(ctx, time.Now())}
		status := http.StatusOK
		if out.Problem != "" {
			out.Status, status = "not ready", http.StatusServiceUnavailable
		}
		if ingestReady != nil && ingestReady() != nil {
			out.Warning = "disk"
		}
		if backups != nil {
			s := backups.Status()
			out.Backup = &readyBackup{State: s.State, Running: s.Running, LastSuccess: s.LastSuccess}
		}
		if !strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(status)
			writeText(w, strings.TrimSuffix(out.Status+": "+out.Problem, ": "))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		err := json.NewEncoder(w).Encode(&out)
		if err != nil {
			log.Printf("readyz: %v", err)
		}
	}
}

// readinessProblem returns a short public reason why the instance is not
// ready, or "" when it is. Detailed causes are logged, not returned.
func (a *App) readinessProblem(ctx context.Context, now time.Time) string {
	err := a.DB.PingContext(ctx)
	if err != nil {
		log.Printf("readyz: sqlite: %v", err)
		return "database"
	}
	if a.ingestFailing(now) {
		return "ingest"
	}
	err = a.CH.Ping(ctx)
	if err != nil {
		log.Printf("readyz: clickhouse: %v", err)
		return "clickhouse"
	}
	return ""
}

func (a *App) ingestFailing(now time.Time) bool {
	since := a.Buffer.FailingSince()
	if since.IsZero() || now.Sub(since) < ingestFailureGrace {
		return false
	}
	log.Printf("readyz: event inserts failing since %s (%d buffered)",
		since.UTC().Format(time.RFC3339), a.Buffer.Len())
	return true
}
