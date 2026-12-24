// Package gate lets a backup cut every ClickHouse table at the same moment.
//
// Inserts and deletions pass through it separately. A backup first waits for
// running deletions, which can take minutes, while inserts continue. Only then
// does it pause inserts, for as long as ClickHouse needs to list its files.
package gate

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/semaphore"
)

const (
	everyone      = 1 << 30
	insertTimeout = 10 * time.Second
)

// Gate is passed by every write to ClickHouse. One that inserts and deletes
// must enter for the deletion first, in the order Hold does.
type Gate struct {
	inserts, deletions *semaphore.Weighted
}

// New returns an open gate.
func New() *Gate {
	return &Gate{inserts: semaphore.NewWeighted(everyone), deletions: semaphore.NewWeighted(everyone)}
}

// Insert waits while a backup holds the gate. Call the result when the rows are stored.
func (g *Gate) Insert(ctx context.Context) (leave func(), err error) { return enter(ctx, g.inserts, 1) }

// Delete waits while a backup holds or is about to hold the gate. Call the
// result when the rows are gone.
func (g *Gate) Delete(ctx context.Context) (leave func(), err error) {
	return enter(ctx, g.deletions, 1)
}

// Hold waits for running writes and keeps new ones out until release.
func (g *Gate) Hold(ctx context.Context) (release func(), err error) {
	allowDeletions, err := enter(ctx, g.deletions, everyone)
	if err != nil {
		return nil, err
	}
	// New inserts wait behind this too, so one that hangs must not hold them up.
	ctx, cancel := context.WithTimeout(ctx, insertTimeout)
	defer cancel()
	allowInserts, err := enter(ctx, g.inserts, everyone)
	if err != nil {
		allowDeletions()
		return nil, err
	}
	return func() {
		allowInserts()
		allowDeletions()
	}, nil
}

func enter(ctx context.Context, s *semaphore.Weighted, n int64) (func(), error) {
	err := s.Acquire(ctx, n)
	if err != nil {
		return nil, fmt.Errorf("wait for a backup to begin: %w", err)
	}
	return func() { s.Release(n) }, nil
}
