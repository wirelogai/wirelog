package buffer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errTestFlush = errors.New("test flush failure")

func newBuffer[T any](batch int, interval time.Duration, onFlush func(context.Context, []T) error) *FlushBuffer[T] {
	return New(Limits{Batch: batch, Bytes: 1 << 20, Interval: interval}, func(*T) int { return 1 }, allOrNone(onFlush))
}

// allOrNone is for tests whose flushes fail as a whole.
func allOrNone[T any](onFlush func(context.Context, []T) error) FlushFunc[T] {
	return func(ctx context.Context, items []T) ([]T, error) { return items, onFlush(ctx, items) }
}

func TestPartOfAFailedFlushIsNotRepeated(t *testing.T) {
	var flushed [][]string
	failing := true
	buf := New(Limits{Batch: 100, Bytes: 10, Interval: time.Hour}, func(s *string) int { return len(*s) },
		func(_ context.Context, items []string) ([]string, error) {
			flushed = append(flushed, items)
			if failing {
				return items[1:], errTestFlush
			}
			return nil, nil
		})
	defer buf.Shutdown(context.Background())
	require.NoError(t, buf.Push("stored", "left"))
	require.ErrorIs(t, buf.Flush(t.Context()), errTestFlush)
	assert.Equal(t, 1, buf.Len())
	require.NoError(t, buf.Push("fits 6"), "what was stored takes no memory any more")
	require.ErrorIs(t, buf.Push("x"), ErrFull)
	failing = false
	require.NoError(t, buf.Flush(t.Context()))
	assert.Equal(t, [][]string{{"stored", "left"}, {"left", "fits 6"}}, flushed)
	assert.Zero(t, buf.Len())
}

func TestFlushOnMaxSize(t *testing.T) {
	var flushed [][]int
	var mu sync.Mutex

	buf := newBuffer(3, time.Hour, func(_ context.Context, items []int) error {
		mu.Lock()
		flushed = append(flushed, items)
		mu.Unlock()
		return nil
	})
	defer buf.Shutdown(context.Background())

	require.NoError(t, buf.Push(1))
	require.NoError(t, buf.Push(2))
	assert.Equal(t, 2, buf.Len())

	require.NoError(t, buf.Push(3)) // triggers flush at maxSize=3
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	require.Len(t, flushed, 1)
	assert.Equal(t, []int{1, 2, 3}, flushed[0])
	mu.Unlock()

	assert.Equal(t, 0, buf.Len())
}

func TestFlushOnInterval(t *testing.T) {
	var flushed [][]string
	var mu sync.Mutex

	buf := newBuffer(100, 100*time.Millisecond, func(_ context.Context, items []string) error {
		mu.Lock()
		flushed = append(flushed, items)
		mu.Unlock()
		return nil
	})
	defer buf.Shutdown(context.Background())

	require.NoError(t, buf.Push("a"))
	require.NoError(t, buf.Push("b"))

	// Wait for interval flush
	time.Sleep(250 * time.Millisecond)

	mu.Lock()
	require.GreaterOrEqual(t, len(flushed), 1)
	assert.Equal(t, []string{"a", "b"}, flushed[0])
	mu.Unlock()
}

func TestFlushEmpty(t *testing.T) {
	callCount := 0
	buf := newBuffer(10, time.Hour, func(_ context.Context, _ []int) error {
		callCount++
		return nil
	})
	defer buf.Shutdown(context.Background())

	err := buf.Flush(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, callCount)
}

func TestFailedFlushRetainsBatchInOrder(t *testing.T) {
	attempt := 0
	var flushed []int
	buf := newBuffer(100, time.Hour, func(_ context.Context, items []int) error {
		attempt++
		if attempt == 1 {
			return errTestFlush
		}
		flushed = append(flushed, items...)
		return nil
	})
	defer buf.Shutdown(context.Background())

	require.NoError(t, buf.Push(1))
	require.NoError(t, buf.Push(2))
	err := buf.Flush(context.Background())
	require.ErrorIs(t, err, errTestFlush)
	assert.Equal(t, 2, buf.Len())

	require.NoError(t, buf.Push(3))
	err = buf.Flush(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2, 3}, flushed)
	assert.Equal(t, 0, buf.Len())
}

func TestPushRefusesWhatDoesNotFit(t *testing.T) {
	failing := true
	buf := New(Limits{Batch: 100, Bytes: 10, Interval: time.Hour}, func(s *string) int { return len(*s) },
		allOrNone(func(context.Context, []string) error {
			if failing {
				return errTestFlush
			}
			return nil
		}))
	defer buf.Shutdown(context.Background())

	require.NoError(t, buf.Push("123456", "7890"))
	require.ErrorIs(t, buf.Push("x"), ErrFull)
	require.ErrorIs(t, buf.Flush(t.Context()), errTestFlush)
	require.ErrorIs(t, buf.Push("x"), ErrFull, "a failed batch still takes memory")
	assert.Equal(t, 2, buf.Len(), "nothing is dropped")

	failing = false
	require.NoError(t, buf.Flush(t.Context()))
	require.ErrorIs(t, buf.Push("larger than", "the limit"), ErrTooLarge, "however empty the buffer is")
	require.NoError(t, buf.Push("0123456789"))
}

func TestPushTakesAllOrNothing(t *testing.T) {
	const batch = 3
	buf := newBuffer(batch, time.Hour, func(context.Context, []int) error { return errTestFlush })
	defer buf.Shutdown(context.Background())
	for range batch*maxBatches - 1 {
		require.NoError(t, buf.Push(1))
	}
	require.ErrorIs(t, buf.Push(2, 3), ErrFull)
	require.NoError(t, buf.Push(4))
	assert.Equal(t, batch*maxBatches, buf.Len())
}

func TestItemsBeingFlushedCount(t *testing.T) {
	entered, leave := make(chan struct{}), make(chan struct{})
	buf := newBuffer(1, time.Hour, func(context.Context, []int) error {
		entered <- struct{}{}
		<-leave
		return nil
	})
	go func() { _ = buf.Push(make([]int, maxBatches)...) }()
	<-entered
	require.ErrorIs(t, buf.Push(1), ErrFull)
	assert.Equal(t, maxBatches, buf.Len())
	close(leave)
	require.NoError(t, buf.Shutdown(t.Context()))
	assert.Zero(t, buf.Len())
	require.ErrorIs(t, buf.Push(1), ErrStopped)
}

func TestShutdownFlushesRemaining(t *testing.T) {
	var flushed []int
	var mu sync.Mutex

	buf := newBuffer(100, time.Hour, func(_ context.Context, items []int) error {
		mu.Lock()
		flushed = append(flushed, items...)
		mu.Unlock()
		return nil
	})

	require.NoError(t, buf.Push(10))
	require.NoError(t, buf.Push(20))
	require.NoError(t, buf.Push(30))

	err := buf.Shutdown(context.Background())
	require.NoError(t, err)

	mu.Lock()
	assert.Equal(t, []int{10, 20, 30}, flushed)
	mu.Unlock()
}

func TestShutdownIdempotent(t *testing.T) {
	buf := newBuffer(10, time.Hour, func(_ context.Context, _ []int) error {
		return nil
	})

	err := buf.Shutdown(context.Background())
	require.NoError(t, err)

	err = buf.Shutdown(context.Background())
	require.NoError(t, err)
}

func TestConcurrentPush(t *testing.T) {
	var total atomic.Int64

	buf := newBuffer(50, time.Hour, func(_ context.Context, items []int) error {
		total.Add(int64(len(items)))
		return nil
	})

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for j := range 100 {
				assert.NoError(t, buf.Push(j))
			}
		})
	}
	wg.Wait()

	err := buf.Shutdown(context.Background())
	require.NoError(t, err)

	remaining := int64(buf.Len())
	assert.Equal(t, int64(1000), total.Load()+remaining)
}

func TestLen(t *testing.T) {
	buf := newBuffer(100, time.Hour, func(_ context.Context, _ []string) error {
		return nil
	})
	defer buf.Shutdown(context.Background())

	assert.Equal(t, 0, buf.Len())
	require.NoError(t, buf.Push("x"))
	assert.Equal(t, 1, buf.Len())
	require.NoError(t, buf.Push("y"))
	assert.Equal(t, 2, buf.Len())

	buf.Flush(context.Background())
	assert.Equal(t, 0, buf.Len())
}

func TestFailingSinceTracksFailureStreak(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	buf := newBuffer(100, time.Hour, func(_ context.Context, _ []int) error {
		if fail.Load() {
			return errTestFlush
		}
		return nil
	})
	defer buf.Shutdown(context.Background())

	assert.True(t, buf.FailingSince().IsZero())

	require.NoError(t, buf.Push(1))
	require.ErrorIs(t, buf.Flush(context.Background()), errTestFlush)
	first := buf.FailingSince()
	require.False(t, first.IsZero())

	require.ErrorIs(t, buf.Flush(context.Background()), errTestFlush)
	assert.Equal(t, first, buf.FailingSince(), "streak start must not move on repeat failures")

	fail.Store(false)
	require.NoError(t, buf.Flush(context.Background()))
	assert.True(t, buf.FailingSince().IsZero())
}

func TestPushBacksOffAfterFailedFlush(t *testing.T) {
	var attempts atomic.Int32
	buf := newBuffer(2, time.Hour, func(context.Context, []int) error {
		attempts.Add(1)
		return errTestFlush
	})
	defer buf.Shutdown(context.Background())

	require.NoError(t, buf.Push(1, 2))
	assert.Equal(t, int32(1), attempts.Load())

	// Subsequent pushes within the backoff window must not hammer onFlush.
	require.NoError(t, buf.Push(3, 4))
	require.NoError(t, buf.Push(5, 6))
	assert.Equal(t, int32(1), attempts.Load())
	assert.Equal(t, 6, buf.Len())

	// Explicit Flush ignores backoff.
	require.ErrorIs(t, buf.Flush(t.Context()), errTestFlush)
	assert.Equal(t, int32(2), attempts.Load())
}

func TestFailedBacklogRetriesInBatchChunks(t *testing.T) {
	var sizes []int
	var flushed []int
	failFirst := true
	buf := newBuffer(3, time.Hour, func(_ context.Context, items []int) error {
		sizes = append(sizes, len(items))
		if failFirst {
			failFirst = false
			return errTestFlush
		}
		flushed = append(flushed, items...)
		return nil
	})
	defer buf.Shutdown(context.Background())

	// First flush fails with 4 items, then 3 more arrive during backoff.
	require.NoError(t, buf.Push(1, 2, 3, 4))
	require.NoError(t, buf.Push(5, 6, 7))
	assert.Equal(t, []int{4}, sizes)

	// Explicit Flush drains the backlog starting with a single Batch-sized chunk,
	// preserving item order and clearing the buffer cleanly.
	require.NoError(t, buf.Flush(t.Context()))
	assert.Equal(t, []int{4, 3, 4}, sizes)
	assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7}, flushed)
	assert.Zero(t, buf.Len())
}
