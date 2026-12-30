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

const (
	// maxBatches is how many full batches may wait while flushes fail.
	maxBatches = 10
	// minHealthyFlush caps coalesced bursts to a moderate ClickHouse insert size
	// without breaking callers or tests that use tiny Batch values.
	minHealthyFlush = 2000
	// retryBase and retryMax bound the pause between automatic flush retries after
	// a failure, so callers do not hammer ClickHouse while it is recovering.
	retryBase = 250 * time.Millisecond
	retryMax  = 5 * time.Second
)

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
	// retryAt (UnixNano) and retryDelay pace automatic retries after a failed flush.
	retryAt    int64
	retryDelay time.Duration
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
			_ = b.flush(context.Background(), false)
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
	shouldFlush := len(b.items) >= b.limits.Batch && (b.retryAt == 0 || time.Now().UnixNano() >= b.retryAt)
	b.mu.Unlock()

	if shouldFlush {
		_ = b.flush(context.Background(), false)
	}
	return nil
}

// Flush hands on everything pushed before it was called.
func (b *FlushBuffer[T]) Flush(ctx context.Context) error {
	return b.flush(ctx, true)
}

func (b *FlushBuffer[T]) flush(ctx context.Context, explicit bool) error {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()

	b.mu.Lock()
	if !explicit && b.retryAt != 0 && time.Now().UnixNano() < b.retryAt {
		b.mu.Unlock()
		return nil
	}
	target := len(b.items)
	b.mu.Unlock()

	for target > 0 {
		batch, err := b.flushOnce(ctx, target)
		if err != nil {
			return err
		}
		if batch == 0 {
			return nil
		}
		target -= batch
	}
	return nil
}

// flushOnce sends up to one chunk of buffered items. While healthy it caps a
// single flush at 2*Batch so bursts do not turn into giant ClickHouse inserts;
// after a failure it drops to Batch so recovery needs less memory.
func (b *FlushBuffer[T]) flushOnce(ctx context.Context, limit int) (int, error) {
	b.mu.Lock()
	if len(b.items) == 0 {
		b.mu.Unlock()
		return 0, nil
	}
	maxChunk := 0
	if b.limits.Batch > 0 {
		if b.retryDelay > 0 {
			maxChunk = b.limits.Batch
		} else {
			maxChunk = max(b.limits.Batch*2, minHealthyFlush)
		}
	}
	var batch []T
	var batchBytes int
	if maxChunk > 0 && len(b.items) > maxChunk {
		n := min(maxChunk, limit)
		batch = slices.Clone(b.items[:n])
		b.items = slices.Clone(b.items[n:])
		for i := range batch {
			batchBytes += b.size(&batch[i])
		}
	} else {
		batch, batchBytes = b.items, b.bytes
		b.items = nil
	}
	b.flushing, b.flushingBytes = len(batch), batchBytes
	b.mu.Unlock()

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
		if b.retryDelay == 0 {
			b.retryDelay = retryBase
		} else {
			b.retryDelay = min(b.retryDelay*2, retryMax)
		}
		b.retryAt = time.Now().Add(b.retryDelay).UnixNano()
	} else {
		b.failingSince.Store(0)
		b.retryDelay = 0
		b.retryAt = 0
	}
	b.flushing, b.flushingBytes = 0, 0
	return len(batch), err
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
