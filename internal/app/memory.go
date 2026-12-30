package app

import (
	"context"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"time"
)

const (
	// goMemoryLimit is above what the server may hold on purpose: 128 MB of request
	// bodies and 64 MB of buffered events. Below that, Go would collect garbage
	// without pause just when most requests arrive.
	goMemoryLimit = 256 << 20

	idleTrimInterval   = 6 * time.Second
	idleAllocThreshold = 2 << 20
	idleHeapThreshold  = 10 << 20
)

// LimitMemory keeps garbage from piling up during a burst, unless GOMEMLIMIT says otherwise.
func LimitMemory() {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(goMemoryLimit)
	}
}

type heapSample struct {
	objects uint64
	free    uint64
	allocs  uint64
}

func readHeapSample() heapSample {
	samples := [3]metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/gc/heap/allocs:bytes"},
	}
	metrics.Read(samples[:])
	return heapSample{
		objects: metricUint64(samples[0]),
		free:    metricUint64(samples[1]),
		allocs:  metricUint64(samples[2]),
	}
}

func metricUint64(s metrics.Sample) uint64 {
	if s.Value.Kind() == metrics.KindUint64 {
		return s.Value.Uint64()
	}
	return 0
}

// idleMemoryTrimmer returns burst heap pages to the OS once traffic goes quiet,
// rather than holding dead burst allocations until Go's 2-minute forced GC.
type idleMemoryTrimmer struct {
	lastAllocs      uint64
	lastTrimAllocs  uint64
	activeSinceTrim bool
}

func newIdleMemoryTrimmer(initial heapSample) *idleMemoryTrimmer {
	return &idleMemoryTrimmer{
		lastAllocs:     initial.allocs,
		lastTrimAllocs: initial.allocs,
	}
}

func (t *idleMemoryTrimmer) shouldTrim(now heapSample) bool {
	var delta uint64
	if now.allocs >= t.lastAllocs {
		delta = now.allocs - t.lastAllocs
	}
	t.lastAllocs = now.allocs

	if delta >= idleAllocThreshold {
		// Busy right now; wait for a quiet window before reclaiming.
		t.activeSinceTrim = true
		return false
	}
	if !t.activeSinceTrim && now.allocs >= t.lastTrimAllocs && now.allocs-t.lastTrimAllocs >= idleHeapThreshold {
		t.activeSinceTrim = true
	}
	if !t.activeSinceTrim || now.objects+now.free <= idleHeapThreshold {
		return false
	}
	t.activeSinceTrim = false
	t.lastTrimAllocs = now.allocs
	return true
}

func runIdleMemoryTrimmer(ctx context.Context) {
	trimmer := newIdleMemoryTrimmer(readHeapSample())
	ticker := time.NewTicker(idleTrimInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if trimmer.shouldTrim(readHeapSample()) {
				debug.FreeOSMemory()
			}
		}
	}
}
