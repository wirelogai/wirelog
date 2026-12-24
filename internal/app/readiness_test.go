package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"wirelog/internal/buffer"
	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errTestInsert = errors.New("test insert failure")

func TestIngestFailing_AfterGrace(t *testing.T) {
	buf := buffer.New(buffer.Limits{Batch: 100, Bytes: bufferBytes, Interval: time.Hour}, (*service.EnrichedEvent).Size, func(_ context.Context, events []service.EnrichedEvent) ([]service.EnrichedEvent, error) {
		return events, errTestInsert
	})
	t.Cleanup(func() { _ = buf.Shutdown(context.Background()) })
	a := &App{Buffer: buf}

	assert.False(t, a.ingestFailing(time.Now().Add(time.Hour)))
	require.NoError(t, buf.Push(service.EnrichedEvent{}))
	require.ErrorIs(t, buf.Flush(context.Background()), errTestInsert)
	assert.False(t, a.ingestFailing(time.Now()), "within grace period")
	assert.True(t, a.ingestFailing(time.Now().Add(ingestFailureGrace)))
}
