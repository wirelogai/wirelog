//go:build runtimetest

package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A backup and an erasure first store what is in memory. A visitor's request with
// events in very many months used to make that impossible until a restart.
func TestNoRequestStopsBackupsAndErasures(t *testing.T) {
	t.Parallel()
	address := testBucketURL(t)
	slow := func(s *supervisor) { s.cfg.BufferFlushMs, s.cfg.BufferMaxSize = 600_000, 100_000 }
	a := start(t, t.TempDir(), address, slow)
	a.Timeout = 2 * time.Minute // a dozen ClickHouse servers share the processors of a small CI machine
	a.project(t)
	a.firstBackup(t)
	months := func(user string) string {
		events := make([]map[string]string, 2000)
		for i := range events {
			at := time.Date(1971, time.Month(1+i), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
			events[i] = map[string]string{"event_type": "x", "user_id": user, "time": at, "insert_id": strconv.Itoa(i)}
		}
		body, err := json.Marshal(map[string]any{"events": events})
		require.NoError(t, err)
		return string(body)
	}

	a.must(t, http.StatusOK, http.MethodPost, "/track", months("attacker"))
	a.track(t, "kept", "erased")
	a.backUp(t)
	a.must(t, http.StatusOK, http.MethodPost, "/track", months("attacker again"))
	assert.Contains(t, a.must(t, http.StatusOK, http.MethodDelete, "/api/gdpr/users/erased", ""), `"deleted"`)
	a.backUp(t)
	a.close(t)

	b := elsewhere(t, a, address)
	defer b.close(t)
	assert.Contains(t, b.users(t), "kept")
	assert.NotContains(t, b.users(t), "erased")
}
