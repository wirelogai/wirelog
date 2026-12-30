package handler

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuerySlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var slots querySlots
		take := func(project string) func() {
			release, err := slots.acquire(t.Context(), project)
			require.NoError(t, err)
			return release
		}
		refused := func(project string) {
			start := time.Now()
			_, err := slots.acquire(t.Context(), project)
			require.ErrorIs(t, err, errQueryBusy)
			assert.Equal(t, querySlotWait, time.Since(start))
		}
		first, second := take("a"), take("a")
		refused("a")
		third, fourth := take("b"), take("b")
		refused("c")

		// A waiting query runs as soon as a slot is free.
		go func() {
			time.Sleep(time.Second)
			third()
		}()
		start := time.Now()
		fifth := take("c")
		assert.Equal(t, time.Second, time.Since(start))

		// A caller that went away gives up its place.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := slots.acquire(ctx, "a")
		require.ErrorIs(t, err, errQueryBusy)

		for _, release := range []func(){first, second, fourth, fifth} {
			release()
		}
		assert.Empty(t, slots.projects)
		assert.Empty(t, slots.server)
	})
}

func TestQuerySlotsLowMemoryLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var slots querySlots
		first, err := slots.acquireWithLimit(t.Context(), "a", queriesAtOnceLowMem)
		require.NoError(t, err)

		go func() {
			time.Sleep(time.Second)
			first()
		}()
		start := time.Now()
		second, err := slots.acquireWithLimit(t.Context(), "b", queriesAtOnceLowMem)
		require.NoError(t, err)
		assert.Equal(t, time.Second, time.Since(start))
		second()
	})
}

func TestExplainQueryErrorMemoryVariants(t *testing.T) {
	perQuery := explainQueryError(t.Context(), &clickhouse.Exception{Code: 241, Message: "Memory limit (for query) exceeded"})
	var qErr *queryError
	require.ErrorAs(t, perQuery, &qErr)
	assert.Equal(t, http.StatusBadRequest, qErr.status)
	assert.Contains(t, qErr.message, "too much memory")

	serverBusy := explainQueryError(t.Context(), &clickhouse.Exception{Code: 241, Message: "Memory limit (total) exceeded"})
	require.ErrorAs(t, serverBusy, &qErr)
	assert.Equal(t, http.StatusServiceUnavailable, qErr.status)
	assert.Contains(t, qErr.message, "try again")

	userBusy := explainQueryError(t.Context(), &clickhouse.Exception{Code: 241, Message: "Memory limit (for user) exceeded"})
	require.ErrorAs(t, userBusy, &qErr)
	assert.Equal(t, http.StatusServiceUnavailable, qErr.status)

	tempDisk := explainQueryError(t.Context(), &clickhouse.Exception{Code: 396, Message: "Limit for temporary files size exceeded"})
	require.ErrorAs(t, tempDisk, &qErr)
	assert.Contains(t, qErr.message, "too much memory")
	assert.Equal(t, http.StatusBadRequest, qErr.status)
}
