package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIdleMemoryTrimmer(t *testing.T) {
	t.Parallel()

	trimmer := newIdleMemoryTrimmer(heapSample{objects: 2 << 20, free: 1 << 20, allocs: 5 << 20})

	// Quiet startup below threshold never trims.
	assert.False(t, trimmer.shouldTrim(heapSample{objects: 2 << 20, free: 1 << 20, allocs: 5 << 20}))

	// Active burst does not trim while allocations keep arriving.
	assert.False(t, trimmer.shouldTrim(heapSample{objects: 30 << 20, free: 10 << 20, allocs: 100 << 20}))
	assert.False(t, trimmer.shouldTrim(heapSample{objects: 25 << 20, free: 15 << 20, allocs: 120 << 20}))

	// First quiet window after burst trims once.
	assert.True(t, trimmer.shouldTrim(heapSample{objects: 20 << 20, free: 10 << 20, allocs: 120<<20 + 500<<10}))

	// Subsequent quiet windows do not re-trim even if live heap stays above threshold.
	assert.False(t, trimmer.shouldTrim(heapSample{objects: 15 << 20, free: 2 << 20, allocs: 120<<20 + 600<<10}))
	assert.False(t, trimmer.shouldTrim(heapSample{objects: 15 << 20, free: 2 << 20, allocs: 120<<20 + 700<<10}))

	// Slow trickle (< idleAllocThreshold per tick) accumulating past idleHeapThreshold trims once.
	allocs := uint64(120<<20 + 700<<10)
	trimmed := 0
	for range 12 {
		allocs += 1 << 20
		if trimmer.shouldTrim(heapSample{objects: 15 << 20, free: 2 << 20, allocs: allocs}) {
			trimmed++
		}
	}
	assert.Equal(t, 1, trimmed)
	assert.False(t, trimmer.shouldTrim(heapSample{objects: 15 << 20, free: 2 << 20, allocs: allocs}))
}
