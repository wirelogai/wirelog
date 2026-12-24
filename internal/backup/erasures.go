package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"time"
)

// A backup can only repeat the erasures its SQLite copy knows. One made later
// would be undone if the disk were lost before the next backup, so each is also
// written to the bucket when it is made, and applied by a restore.
const erasuresKey = "erasures/"

const (
	erasureTimeout = 10 * time.Second
	// erasureMargin is how far a clock may have moved back between a backup and an
	// erasure after it. Repeating an older one changes nothing.
	erasureMargin = 7 * 24 * time.Hour
)

// Erasures are the application's records of deleted users.
type Erasures interface {
	// PendingBucketErasures returns those that are not in the bucket yet, by
	// ID, as given to RecordErasure.
	PendingBucketErasures(ctx context.Context) (map[string][]byte, error)
	MarkErasureStored(ctx context.Context, id string) error
}

// RecordErasure writes one erasure to the bucket. After nil every restore will
// repeat it; after an error it is still pending, and is brought there later.
// Without a bucket it does nothing.
func (m *Manager) RecordErasure(ctx context.Context, id string, body []byte) error {
	if m.opts.Session.bucket == nil {
		return nil
	}
	if !m.connected() {
		return ErrNotConnected // whether this disk is current is not known yet
	}
	ctx, cancel := context.WithTimeout(ctx, erasureTimeout)
	defer cancel()
	// Only the holder writes: the bucket of a successor would not be ours.
	err := m.opts.Session.lease.renew(ctx)
	if err != nil {
		return err
	}
	return m.putErasure(ctx, id, body)
}

func (m *Manager) connected() bool {
	yes := false
	m.tracker.update(func() { yes = m.tracker.connected })
	return yes
}

func (m *Manager) putErasure(ctx context.Context, id string, body []byte) error {
	_, err := m.opts.Session.bucket.putNew(ctx, erasuresKey+id, body)
	if !errors.Is(err, errConditionFailed) {
		return err
	}
	// An earlier attempt may have arrived although its answer was lost. But a
	// store also refuses when two writes meet, and may have kept neither.
	obj, getErr := m.opts.Session.bucket.get(ctx, erasuresKey+id)
	if getErr != nil || !bytes.Equal(obj.body, body) {
		return err
	}
	return nil
}

// storeErasures brings the erasures made while the bucket was away to it.
func (m *Manager) storeErasures(ctx context.Context) error {
	m.erasures.Lock()
	defer m.erasures.Unlock()
	return m.storePending(ctx)
}

// storePending stops as soon as anyone finds the lease lost: the bucket is a
// successor's then. The caller holds m.erasures.
func (m *Manager) storePending(ctx context.Context) error {
	lease := m.opts.Session.lease
	storing, cancel := lease.whileHeld(ctx)
	defer cancel()
	err := m.storeEach(storing)
	if err != nil && storing.Err() != nil && ctx.Err() == nil {
		return lease.renew(ctx) // says who took it
	}
	return err
}

func (m *Manager) storeEach(ctx context.Context) error {
	pending, err := m.source.Erasures.PendingBucketErasures(ctx)
	if err != nil {
		return fmt.Errorf("list erasures that are not in the bucket: %w", err)
	}
	for id, body := range pending {
		if !m.opts.Session.lease.fresh() {
			err = m.opts.Session.lease.renew(ctx)
			if err != nil {
				return err
			}
		}
		err = m.putErasure(ctx, id, body)
		if err != nil {
			return fmt.Errorf("store an erasure in the bucket: %w", err)
		}
		err = m.source.Erasures.MarkErasureStored(ctx, id)
		if err != nil {
			return fmt.Errorf("note that an erasure is in the bucket: %w", err)
		}
	}
	return nil
}

// storeErasuresAgain does what fits between two heartbeats, since a renewal
// waits for it, and leaves the rest and any failure to the next one.
func (m *Manager) storeErasuresAgain(ctx context.Context) {
	if !m.connected() {
		return // a restore is running, or this disk may turn out to be stale
	}
	if !m.erasures.TryLock() {
		return // a backup is bringing them
	}
	defer m.erasures.Unlock()
	ctx, cancel := context.WithTimeout(ctx, m.opts.Session.timing.LeaseRenew/2)
	defer cancel()
	err := m.storePending(ctx)
	if err != nil && ctx.Err() == nil {
		log.Printf("Backups: %s. Trying again soon", m.opts.Redactor.String(err.Error()))
	}
}

// erasureLimit is the time before which every erasure is in a backup, by the
// store's clock. It is zero, so that none counts as old, if a clock was ahead.
func (s *Session) erasureLimit(m *Manifest) (time.Time, error) {
	made, err := idTime(m.ID)
	if err != nil {
		return time.Time{}, err
	}
	now := s.bucket.Now()
	if made.After(now.Add(time.Hour)) || m.StartedAt.After(now.Add(time.Hour)) {
		return time.Time{}, nil
	}
	return made.Add(-erasureMargin), nil
}

// erasuresSince returns the erasures that a backup may lack, by object.
func (s *Session) erasuresSince(ctx context.Context, m *Manifest) (map[string][]byte, error) {
	limit, err := s.erasureLimit(m)
	if err != nil {
		return nil, err
	}
	names, err := s.bucket.listErasures(ctx)
	if err != nil {
		return nil, err
	}
	bodies := make(map[string][]byte)
	size := 0
	for name, written := range names {
		if written.Before(limit) {
			continue
		}
		obj, getErr := s.bucket.get(ctx, erasuresKey+name)
		if getErr != nil {
			return nil, fmt.Errorf("erasure %s: %w", name, getErr)
		}
		size += len(obj.body)
		if size > maxErasures {
			return nil, fmt.Errorf("the recorded erasures: %w", errTooLarge)
		}
		bodies[erasuresKey+name] = obj.body
	}
	return bodies, nil
}

// dropErasures removes those that even the oldest backup already contains.
func (s *Session) dropErasures(ctx context.Context, oldest *Manifest) error {
	limit, err := s.erasureLimit(oldest)
	if err != nil {
		return err
	}
	names, err := s.bucket.listErasures(ctx)
	if err != nil {
		return err
	}
	for name, written := range names {
		if !written.Before(limit) {
			delete(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	err = s.lease.renew(ctx)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		err = s.bucket.delete(ctx, erasuresKey+name)
		if err != nil {
			return err
		}
	}
	return nil
}
