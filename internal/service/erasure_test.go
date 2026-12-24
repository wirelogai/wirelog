package service

import (
	"context"
	"testing"

	"wirelog/internal/gate"

	"github.com/stretchr/testify/require"
)

// The hourly retry must not hold up a stop behind an erasure that is running.
func TestRepeatedErasuresStopWaitingWhenTheServerStops(t *testing.T) {
	s := NewErasureService(nil, nil, gate.New(), nil, nil)
	s.turn <- struct{}{}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	for _, err := range s.repeat(ctx, make([]Erasure, maxErasuresAtOnce+1)) {
		require.ErrorIs(t, err, context.Canceled)
	}
}
