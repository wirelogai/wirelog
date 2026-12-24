// Package buffer collects items in memory and hands them on in batches.
package buffer

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrFull means the buffer holds as much as it may until a flush succeeds.
	ErrFull = errors.New("the buffer is full")
	// ErrTooLarge means that the items take more memory than the buffer ever may.
	ErrTooLarge = errors.New("the items are larger than the buffer")
	// ErrStopped means Shutdown was called.
	ErrStopped = errors.New("the buffer is stopped")
)

// maxBatches is how many full batches may wait while flushes fail.
const maxBatches = 10

// Limits says when a buffer flushes and how much it holds.
type Limits struct {
	// Batch is how many items cause a flush.
	Batch int
	// Bytes is the most memory that items may take, by the buffer's size function.
	Bytes    int
	Interval time.Duration
}

// FlushFunc hands on items. With an error it returns those to try again.
type FlushFunc[T any] func(ctx context.Context, items []T) (left []T, err error)

// FlushBuffer batches items and flushes them when a batch is full or the
// interval has passed. What a failed flush leaves is kept and tried again.
type FlushBuffer[T any] struct {
	onFlush FlushFunc[T]
	size    func(*T) int
	ticker  *time.Ticker
	done    chan struct{}
	items   []T
	limits  Limits
	// flushing is what a running flush holds; it still counts against the limits.
	flushing int
	// bytes is the size of all items, flushingBytes of those being flushed.
	bytes, flushingBytes int
	// failingSince holds the UnixNano time of the first flush failure in the
	// current failure streak, or 0 while flushes are succeeding.
	failingSince atomic.Int64
	flushMu      sync.Mutex
	mu           sync.Mutex
	stopped      bool
}

// New creates and starts a buffer. size says how much memory an item takes.
func New[T any](limits Limits, size func(*T) int, onFlush FlushFunc[T]) *FlushBuffer[T] {
	b := &FlushBuffer[T]{limits: limits, size: size, onFlush: onFlush, done: make(chan struct{})}
	b.ticker = time.NewTicker(limits.Interval)
	go b.run()
	return b
}

func (b *FlushBuffer[T]) run() {
	for {
		select {
		case <-b.ticker.C:
			_ = b.Flush(context.Background())
		case <-b.done:
			return
		}
	}
}

// Push adds all of the items or, with an error, none. An empty buffer takes any
// number that fits into its memory, so that a small batch size refuses nothing.
func (b *FlushBuffer[T]) Push(items ...T) error {
	bytes := 0
	for i := range items {
		bytes += b.size(&items[i])
	}

	b.mu.Lock()
	held := len(b.items) + b.flushing
	switch {
	case b.stopped:
		b.mu.Unlock()
		return ErrStopped
	case bytes > b.limits.Bytes:
		b.mu.Unlock()
		return ErrTooLarge
	case b.bytes+bytes > b.limits.Bytes || held > 0 && held+len(items) > b.limits.Batch*maxBatches:
		b.mu.Unlock()
		return ErrFull
	}
	b.items = append(b.items, items...)
	b.bytes += bytes
	batchFull := len(b.items) >= b.limits.Batch
	b.mu.Unlock()

	if batchFull {
		_ = b.Flush(context.Background())
	}
	return nil
}

// Flush hands on everything pushed before it was called.
func (b *FlushBuffer[T]) Flush(ctx context.Context) error {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()

	b.mu.Lock()
	batch := b.items
	b.items, b.flushing, b.flushingBytes = nil, len(batch), b.bytes
	b.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}

	left, err := b.onFlush(ctx, batch)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.bytes -= b.flushingBytes
	if err != nil {
		for i := range left {
			b.bytes += b.size(&left[i])
		}
		b.items = append(slices.Clip(left), b.items...)
		b.failingSince.CompareAndSwap(0, time.Now().UnixNano())
	} else {
		b.failingSince.Store(0)
	}
	b.flushing, b.flushingBytes = 0, 0
	return err
}

// Shutdown refuses further items and flushes the rest.
func (b *FlushBuffer[T]) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return nil
	}
	b.stopped = true
	b.mu.Unlock()

	b.ticker.Stop()
	close(b.done)
	return b.Flush(ctx)
}

// Len returns how many items are not flushed yet.
func (b *FlushBuffer[T]) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.items) + b.flushing
}

// FailingSince returns when the current streak of failed flushes began, or the
// zero time if the most recent flush succeeded.
func (b *FlushBuffer[T]) FailingSince() time.Time {
	since := b.failingSince.Load()
	if since == 0 {
		return time.Time{}
	}
	return time.Unix(0, since)
}
