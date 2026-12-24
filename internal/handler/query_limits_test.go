package handler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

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
