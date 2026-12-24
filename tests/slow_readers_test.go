package tests

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An answer stays in memory until its reader has taken it. So a project has room
// for a few large ones, which it can't take from another project.
func TestSlowReadersOfLargeAnswers(t *testing.T) {
	deps := setupDeps(t)
	server := httptest.NewServer(deps)
	t.Cleanup(server.Close) // after the connections, which it would wait for
	project, other := createTestProject(t, deps, "slow readers"), createTestProject(t, deps, "other")
	for _, p := range []*testProject{project, other} {
		wide := make([]service.EnrichedEvent, 22)
		for i := range wide {
			wide[i] = service.EnrichedEvent{ProjectID: p.ID, InsertID: strconv.Itoa(i), EventType: "wide", UserID: "u",
				EventProperties: map[string]string{"text": strings.Repeat("x", 400<<10)}}
		}
		storeEvents(t, deps, wide...)
	}

	// ask returns the status and a function that reads the rest of the answer. Until
	// then the server is stuck: an answer is larger than what the network buffers.
	ask := func(key, q string) (int, func() int64) {
		conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(time.Minute)))
		body := fmt.Sprintf(`{"q":%q,"format":"json"}`, q)
		_, err = fmt.Fprintf(conn, "POST /query HTTP/1.1\r\nHost: wirelog\r\nConnection: close\r\nX-Api-Key: %s\r\nContent-Length: %d\r\n\r\n%s", key, len(body), body)
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp.StatusCode, func() int64 {
			n, copyErr := io.Copy(io.Discard, resp.Body)
			require.NoError(t, copyErr)
			return n
		}
	}
	const large = "wide | list | limit 22"
	reading := make([]func() int64, 0, 3)
	for range 3 {
		status, read := ask(project.SecretKey, large)
		require.Equal(t, http.StatusOK, status)
		reading = append(reading, read)
	}
	status, read := ask(project.SecretKey, large)
	assert.Equal(t, http.StatusTooManyRequests, status, "the project's room is used up")
	read()
	status, read = ask(project.SecretKey, "wide | count")
	assert.Equal(t, http.StatusOK, status, "an ordinary answer")
	read()
	status, read = ask(other.SecretKey, large)
	assert.Equal(t, http.StatusOK, status, "another project")
	assert.Greater(t, read(), int64(8<<20))

	for _, finish := range reading {
		assert.Greater(t, finish(), int64(8<<20), "a slow reader gets everything")
	}
	require.Eventually(t, func() bool {
		status, read = ask(project.SecretKey, large)
		read()
		return status == http.StatusOK
	}, 10*time.Second, 100*time.Millisecond)
}
