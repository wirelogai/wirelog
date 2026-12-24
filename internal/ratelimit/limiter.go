// Package ratelimit counts events in fixed windows, in memory.
package ratelimit

import (
	"sync"
	"time"
)

// maxKeys bounds memory when callers send many distinct keys. It holds for each
// scope and window.
const maxKeys = 20_000

// Check is one counter to add to, and the most it may reach within its window.
type Check struct {
	// Scope sets apart keys that strangers can make up, so that they can only fill
	// their own table. Once it is full, new keys pass without being counted: leave
	// the scope empty for a limit that must always hold.
	Scope  string
	Key    string
	Window time.Duration
	Limit  int
	// Weight is how much to add; zero counts as one.
	Weight int
}

// Limiter counts checks in fixed windows. Counters start again when the process
// does. The zero value is not usable; call New.
type Limiter struct {
	windows map[time.Duration]*window
	maxKeys int
	mu      sync.Mutex
}

type window struct {
	start  time.Time
	counts map[string]map[string]int
}

// New creates an empty limiter.
func New() *Limiter {
	return &Limiter{windows: make(map[time.Duration]*window), maxKeys: maxKeys}
}

// Allow reports whether Take has nothing to wait for.
func (l *Limiter) Allow(now time.Time, checks ...Check) bool { return l.Take(now, checks...) == 0 }

// Take adds to every counter if all of them stay within their limits, and
// otherwise to none: what is refused uses nothing up. It returns how long to wait
// for the windows that refused, or zero.
func (l *Limiter) Take(now time.Time, checks ...Check) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	var wait time.Duration
	for _, c := range checks {
		if l.counts(now, c)[c.Key]+max(c.Weight, 1) > c.Limit {
			wait = max(wait, now.Truncate(c.Window).Add(c.Window).Sub(now))
		}
	}
	if wait > 0 {
		return wait
	}
	for _, c := range checks {
		counts := l.counts(now, c)
		if _, known := counts[c.Key]; known || c.Scope == "" || len(counts) < l.maxKeys {
			counts[c.Key] += max(c.Weight, 1)
		}
	}
	return 0
}

// Refund takes back what Allow added at a time, for something that did not happen.
func (l *Limiter) Refund(at time.Time, checks ...Check) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range checks {
		w := l.windows[c.Window]
		if w == nil || !w.start.Equal(at.Truncate(c.Window)) {
			continue // counted in a window that is over
		}
		if counts := w.counts[c.Scope]; counts[c.Key] > 0 {
			counts[c.Key] -= max(c.Weight, 1)
		}
	}
}

func (l *Limiter) counts(now time.Time, c Check) map[string]int {
	start := now.Truncate(c.Window)
	w := l.windows[c.Window]
	if w == nil || !w.start.Equal(start) {
		w = &window{start: start, counts: map[string]map[string]int{}}
		l.windows[c.Window] = w
	}
	if w.counts[c.Scope] == nil {
		w.counts[c.Scope] = map[string]int{}
	}
	return w.counts[c.Scope]
}
