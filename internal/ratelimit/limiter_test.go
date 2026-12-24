package ratelimit

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestAllowCountsWithinWindowAndResets(t *testing.T) {
	l := New()
	now := time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC)
	check := Check{Key: "a", Window: time.Minute, Limit: 2}

	assert.True(t, l.Allow(now, check))
	assert.True(t, l.Allow(now, check))
	assert.False(t, l.Allow(now, check))
	assert.True(t, l.Allow(now, Check{Key: "b", Window: time.Minute, Limit: 2}), "keys are independent")
	assert.True(t, l.Allow(now.Add(time.Minute), check), "a new window starts at zero")
}

func TestAllowUsesWeight(t *testing.T) {
	l := New()
	now := time.Now()
	assert.True(t, l.Allow(now, Check{Key: "a", Window: time.Hour, Limit: 10, Weight: 10}))
	assert.False(t, l.Allow(now, Check{Key: "a", Window: time.Hour, Limit: 10}))
	assert.False(t, l.Allow(now, Check{Key: "b", Window: time.Hour, Limit: 10, Weight: 11}))
}

func TestAllowRequiresEveryCheck(t *testing.T) {
	l := New()
	now := time.Now()
	assert.True(t, l.Allow(now))
	assert.False(t, l.Allow(now,
		Check{Key: "min", Window: time.Minute, Limit: 0},
		Check{Key: "hour", Window: time.Hour, Limit: 5},
	))
	assert.Zero(t, l.windows[time.Hour].counts[""]["hour"], "what is refused uses nothing up")
}

func TestTakeSaysHowLongToWait(t *testing.T) {
	l := New()
	now := time.Date(2026, 1, 1, 12, 59, 30, 0, time.UTC)
	minute, hour, day := Check{Key: "a", Window: time.Minute}, Check{Key: "a", Window: time.Hour, Limit: 1}, Check{Key: "a", Window: 24 * time.Hour}
	assert.Zero(t, l.Take(now, hour))
	assert.Equal(t, 30*time.Second, l.Take(now, minute))
	assert.Equal(t, 30*time.Second, l.Take(now, hour))
	assert.Equal(t, 11*time.Hour+30*time.Second, l.Take(now, minute, day, hour), "the longest one")
}

func TestAllowBoundsMemory(t *testing.T) {
	l := New()
	l.maxKeys = 10
	now := time.Now().Truncate(time.Hour)
	for i := range 1000 {
		assert.True(t, l.Allow(now, Check{Scope: "a", Key: strconv.Itoa(i), Window: time.Hour, Limit: 1}))
	}
	assert.Len(t, l.windows[time.Hour].counts["a"], 10)
	assert.False(t, l.Allow(now, Check{Scope: "a", Key: "1", Window: time.Hour, Limit: 1}), "counted keys keep their limit")
	other := Check{Scope: "b", Key: "new", Window: time.Hour, Limit: 1}
	assert.True(t, l.Allow(now, other))
	assert.False(t, l.Allow(now, other), "another scope has its own room")
	fixed := Check{Key: "fixed", Window: time.Hour, Limit: 1}
	for i := range 20 {
		l.Allow(now, Check{Key: strconv.Itoa(i), Window: time.Hour, Limit: 1})
	}
	assert.True(t, l.Allow(now, fixed))
	assert.False(t, l.Allow(now, fixed), "without a scope every key is counted")
}

func TestAllowIsSafeInParallel(t *testing.T) {
	l := New()
	now := time.Now()
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if l.Allow(now, Check{Key: "a", Window: time.Hour, Limit: 40}) {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int64(40), allowed.Load())
}
