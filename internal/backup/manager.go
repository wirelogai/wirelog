// Package backup copies a WireLog instance to an S3-compatible bucket and
// brings it back.
//
// Three rules shape it. Only the holder of the bucket's lease writes. A backup
// exists once instance.json lists it, which is the last step. A disk goes
// live only after a restore has been verified from end to end.
package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"wirelog/internal/gate"
	"wirelog/internal/instance"
	"wirelog/internal/secret"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	firstRetry     = time.Minute
	cleanupTimeout = 2 * time.Minute
	flushTimeout   = time.Minute
	purgeEvery     = fullEvery
)

var (
	// ErrDisabled means no bucket is configured.
	ErrDisabled = errors.New("backups are off: no bucket is configured")
	// ErrNotConnected means the bucket has not been usable since the start.
	ErrNotConnected = errors.New("backups are not possible right now")

	errIDsTaken = errors.New("other attempts keep taking the names for this backup")
	errStopped  = errors.New("stopped before the backup finished")
)

// Options configures a Manager.
type Options struct {
	Session *Session
	Dir     *instance.Dir
	// Gate is the one that every write to ClickHouse passes.
	Gate      *gate.Gate
	Redactor  *secret.Redactor
	Failpoint Failpoint
	// Now replaces the store's clock in tests of retention.
	Now      func() time.Time
	Version  string
	Interval time.Duration
	Retain   time.Duration
	// Connected says the session already holds the lease.
	Connected bool
	// Immediately makes a backup now instead of when the next one is due, as
	// after a restore, to mark every older disk as stale.
	Immediately bool
}

// Source is the running server that is backed up.
type Source struct {
	DB *sql.DB
	CH driver.Conn
	// Flush stores every event accepted before the call.
	Flush func(ctx context.Context) error
	// Erasures are the ones to bring to the bucket.
	Erasures Erasures
}

// Manager keeps the lease, makes scheduled backups and removes old ones.
type Manager struct {
	// purged is when deleted rows last left ClickHouse's files. Only Run's
	// goroutine uses it.
	purged time.Time
	opts   Options
	// source and events are set by Run, before tracker.connected.
	source  *Source
	events  *eventStore
	wake    chan struct{}
	tracker tracker
	// erasures is held while pending ones are brought to the bucket.
	erasures sync.Mutex
}

// NewManager prepares a manager. Run starts it.
func NewManager(opts *Options) *Manager {
	m := &Manager{
		opts: *opts, wake: make(chan struct{}, 1),
		tracker: tracker{started: time.Now(), interval: opts.Interval},
	}
	bucket := opts.Session.bucket
	if bucket != nil {
		m.tracker.enabled, m.tracker.status.Bucket = true, bucket.String()
		if m.opts.Now == nil {
			m.opts.Now = bucket.Now
		}
	}
	return m
}

// Status is a snapshot for the UI and /readyz.
func (m *Manager) Status() Status { return m.tracker.snapshot() }

// ReportOutage sets the reason shown while the bucket has not been reached yet.
func (m *Manager) ReportOutage(reason string) {
	m.tracker.update(func() { m.tracker.bucketErr = m.opts.Redactor.String(reason) })
}

// Start asks for a backup outside the schedule and returns at once. Status
// tells how it went. One that is already past storing the buffered events may
// lack some that were accepted since, so another follows it.
func (m *Manager) Start() error {
	var err error
	m.tracker.update(func() {
		switch {
		case !m.tracker.enabled:
			err = ErrDisabled
		case !m.tracker.connected:
			err = fmt.Errorf("%w: %s", ErrNotConnected, m.tracker.bucketErr)
		case !m.tracker.status.Running || m.tracker.begun:
			m.tracker.status.Running = true
			select {
			case m.wake <- struct{}{}:
			default:
			}
		}
	})
	return err
}

// KeepLease renews the lease from the start of the process to its end, also
// during a restore. It returns nil when ctx ends, or an error that must end the
// process at once: another container took the bucket over.
func (m *Manager) KeepLease(ctx context.Context) error {
	if m.opts.Session.bucket == nil {
		<-ctx.Done()
		return nil
	}
	return m.opts.Session.keepLease(ctx, func(err error) {
		m.noteBucket(err)
		if err == nil {
			m.storeErasuresAgain(ctx)
		}
	})
}

// Run makes backups until ctx ends and returns nil, or returns an error that
// must end the process: this disk may not write to the bucket. KeepLease runs
// beside it, and the caller ends ctx when that fails.
func (m *Manager) Run(ctx context.Context, source *Source) error {
	m.source, m.events = source, &eventStore{conn: source.CH, maxHold: maxHold}
	if m.opts.Session.bucket == nil {
		for ctx.Err() == nil {
			m.purge(ctx)
			sleep(ctx, purgeEvery)
		}
		return nil
	}
	if !m.opts.Connected {
		err := m.connect(ctx)
		if err != nil || ctx.Err() != nil {
			return err
		}
	}
	m.tracker.update(func() { m.tracker.connected = true })
	m.storeErasuresAgain(ctx)
	m.schedule(ctx)
	return nil
}

func (m *Manager) noteBucket(err error) {
	text := ""
	if err != nil {
		text = m.opts.Redactor.String(err.Error())
	}
	m.tracker.update(func() {
		if m.tracker.bucketErr != text {
			m.tracker.bucketErr = text
			if text == "" {
				log.Print("Backups: the bucket answers again")
			} else {
				log.Printf("Backups: %s. WireLog keeps running; nothing is backed up until this is fixed", text)
			}
		}
	})
}

// connect waits for a bucket that was unusable at start-up, then applies the
// same decision as a start would.
func (m *Manager) connect(ctx context.Context) error {
	s := m.opts.Session
	for {
		sleep(ctx, s.timing.Reconnect)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // a stop is not a failure
		}
		decision, err := s.Enter(ctx)
		if err != nil {
			return err
		}
		switch decision.Action {
		case instance.Start, instance.Claim:
			err = s.Claim(ctx, m.opts.Dir.View().InstanceID)
			if err != nil {
				s.Release(ctx)
				m.noteBucket(err)
				continue
			}
			m.noteBucket(nil)
			return nil
		case instance.StartUnprotected:
			m.noteBucket(errors.New(decision.Reason)) //nolint:err113 // the text is only shown
			m.purgeWeekly(ctx)
		case instance.Refuse, instance.Fresh, instance.Restore:
			if ctx.Err() != nil {
				return nil //nolint:nilerr // a stop is not a failure
			}
			return fmt.Errorf("%w: %s", ErrRefused, decision.Reason)
		}
	}
}

func (m *Manager) schedule(ctx context.Context) {
	wait := m.firstWait(ctx)
	retry := min(firstRetry, m.opts.Interval)
	for {
		m.tracker.update(func() { m.tracker.status.NextAt = time.Now().Add(wait).UTC() })
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-m.wake:
			timer.Stop()
		}
		err := m.backupOnce(ctx)
		if err == nil {
			wait, retry = m.opts.Interval, min(firstRetry, m.opts.Interval)
			continue
		}
		m.purgeWeekly(ctx)
		wait, retry = retry, min(retry*2, m.opts.Interval)
	}
}

// firstWait continues the schedule of the previous run, so that restarts
// neither skip a backup nor make extra ones.
func (m *Manager) firstWait(ctx context.Context) time.Duration {
	found, err := m.opts.Session.look(ctx)
	if err != nil {
		m.noteBucket(err)
		return min(firstRetry, m.opts.Interval)
	}
	if len(found.manifests) == 0 {
		return 0
	}
	last := found.manifests[len(found.manifests)-1]
	m.tracker.update(func() { m.noteSuccess(last) })
	if m.opts.Immediately {
		return 0
	}
	return min(m.opts.Interval, max(0, m.opts.Interval-time.Since(last.StartedAt)))
}

func (m *Manager) noteSuccess(last *Manifest) {
	m.tracker.status.LastSuccess = last.FinishedAt
	if now := time.Now().UTC(); last.FinishedAt.After(now) {
		m.tracker.status.LastSuccess = now // a clock was ahead: it must not look recent for ever
	}
	m.tracker.status.LastBackup = last.ID
	m.tracker.status.LastKind = last.Kind
}

func (m *Manager) backupOnce(ctx context.Context) error {
	m.tracker.update(func() { m.tracker.status.Running = true })
	began := time.Now()
	manifest, err := m.backup(ctx)
	text := ""
	switch {
	case ctx.Err() != nil && err != nil:
		err = errStopped
	case err != nil:
		text = m.opts.Redactor.String(err.Error())
		log.Printf("Backups: failed: %s", text)
	default:
		log.Printf("Backups: %s backup %s finished in %s, %d bytes of events added",
			manifest.Kind, manifest.ID, time.Since(began).Round(time.Millisecond), manifest.EventsBytes)
	}
	m.tracker.update(func() {
		m.tracker.begun, m.tracker.status.Running = false, len(m.wake) > 0
		m.tracker.runErr = text
		if err == nil {
			m.noteSuccess(manifest)
		}
	})
	if err != nil {
		return err
	}
	retainErr := m.applyRetention(ctx)
	if retainErr != nil && ctx.Err() == nil {
		log.Printf("Backups: could not remove old backups, trying again after the next one: %s", m.opts.Redactor.String(retainErr.Error()))
	}
	return nil
}

func (m *Manager) backup(ctx context.Context) (*Manifest, error) {
	s := m.opts.Session
	err := s.lease.renew(ctx)
	if err != nil {
		return nil, err
	}
	found, err := s.look(ctx)
	if err != nil {
		return nil, err
	}
	base := currentFull(m.opts.Now(), found.manifests)
	if base == "" {
		m.purge(ctx) // a full backup starts a set that never held these rows
	}
	m.tracker.update(func() {
		m.tracker.begun = true
		select {
		case <-m.wake: // this backup is the one asked for
		default:
		}
	})
	// Before the gate, which storing events passes as well.
	err = m.flush(ctx)
	if err != nil {
		return nil, fmt.Errorf("store the events accepted so far: %w", err)
	}
	err = m.storeErasures(ctx)
	if err != nil {
		return nil, err
	}
	next := &Manifest{
		Format: formatVersion, Kind: Full, StartedAt: time.Now().UTC(),
		InstanceID: m.opts.Dir.View().InstanceID, WireLogVersion: m.opts.Version,
	}
	if base != "" {
		next.Kind, next.BaseID = Differential, base
	}
	next.ClickHouseVersion, err = m.events.version(ctx)
	if err != nil {
		return nil, err
	}
	next.ID, err = m.claimID(ctx, found)
	if err != nil {
		return nil, err
	}
	// Recorded before the bucket can list it. If we die between that and
	// anything later, the next start still knows it as ours.
	err = m.opts.Dir.NoteBackup(next.ID)
	if err != nil {
		return nil, fmt.Errorf("note the backup: %w", err)
	}
	size, err := m.events.size(ctx)
	if err != nil {
		return nil, err
	}
	filling, cancel := context.WithTimeoutCause(ctx, transferLimit(size), errTooSlow)
	err = preferTooSlow(filling, m.fill(filling, next))
	cancel()
	if err == nil {
		// The moment the backup begins to exist.
		err = s.commit(ctx, append(slices.Clone(found.complete), next.ID))
	}
	if err != nil {
		if !errors.Is(err, errCommitUnclear) {
			m.discard(ctx, next.ID)
		}
		return nil, err
	}
	m.opts.Failpoint.hit("backup-after-manifest")
	return next, nil
}

// flush is not interrupted by a stop. ClickHouse might have stored the events
// already, and the last flush would then count them in their sessions again.
func (m *Manager) flush(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
	defer cancel()
	return m.source.Flush(ctx)
}

// purgeWeekly keeps deleted rows from staying while no backup succeeds.
func (m *Manager) purgeWeekly(ctx context.Context) {
	if time.Since(m.purged) >= purgeEvery {
		m.purge(ctx)
	}
}

// purge does not stop a backup that comes after it: one with rows too many is
// better than none.
func (m *Manager) purge(ctx context.Context) {
	if m.opts.Dir == nil {
		return // somebody else's ClickHouse
	}
	m.purged = time.Now()
	leave, err := m.opts.Gate.Delete(ctx)
	if err == nil {
		err = m.events.purge(ctx)
		leave()
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("Deleted rows stay in the files for another week: %v", err)
	}
}

// claimID picks a name after every backup that counts, and makes its directory
// this attempt's alone. Unfinished ones far in the future are not a reason to
// follow them there.
func (m *Manager) claimID(ctx context.Context, found *contents) (string, error) {
	s, now := m.opts.Session, m.opts.Now()
	taken := slices.Clone(found.complete)
	for _, id := range found.unfinished {
		began, err := idTime(id)
		if err == nil && began.Before(now.Add(s.timing.UnfinishedAfter)) {
			taken = append(taken, id)
		}
	}
	for range leaseAttempts {
		id := nextID(now, taken)
		_, err := s.bucket.putNew(ctx, backupsKey+id+"/"+claimName, []byte(s.lease.term))
		if !errors.Is(err, errConditionFailed) {
			return id, err
		}
		taken = append(taken, id)
	}
	return "", errIDsTaken
}

func (m *Manager) fill(ctx context.Context, next *Manifest) error {
	s := m.opts.Session
	var err error
	next.Tables, next.EventsBytes, err = m.events.backup(ctx, next.ID, next.BaseID, m.opts.Gate.Hold, func() (io.ReadCloser, error) {
		return s.bucket.open(ctx, backupsKey+next.ID+"/"+eventsDir+"/.backup")
	})
	if err != nil {
		return err
	}
	m.opts.Failpoint.hit("backup-after-events")
	next.SQLite, err = backupSQLite(ctx, m.source.DB, m.opts.Dir.TempDir(), s.bucket, next.ID)
	if err != nil {
		return err
	}
	next.FinishedAt = time.Now().UTC()
	body, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	m.opts.Failpoint.hit("backup-before-manifest")
	key := backupsKey + next.ID + "/" + manifestName
	_, err = s.bucket.putNew(ctx, key, body)
	if err != nil {
		// It may have arrived although the answer was lost.
		obj, readErr := s.bucket.get(ctx, key)
		if readErr != nil || !bytes.Equal(obj.body, body) {
			return err
		}
	}
	return nil
}

// discard removes a failed attempt, so that repeated failures do not pile up.
// Its directory is this attempt's alone and no record lists it. Whatever stays
// behind is removed as unfinished a day later.
func (m *Manager) discard(ctx context.Context, id string) {
	s := m.opts.Session
	if ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	// Ask the bucket. Our clock can have stood still while a successor took over
	// and listed this backup.
	err := s.lease.renew(ctx)
	if err != nil {
		return
	}
	err = s.bucket.deleteTree(ctx, backupsKey+id+"/")
	if err != nil {
		log.Printf("Backups: could not remove the failed attempt %s: %s", id, m.opts.Redactor.String(err.Error()))
		return
	}
	err = m.opts.Dir.ForgetBackups(id)
	if err != nil {
		log.Printf("Backups: could not forget the failed attempt %s: %v", id, err)
	}
}

func (m *Manager) applyRetention(ctx context.Context) error {
	s := m.opts.Session
	found, err := s.look(ctx)
	if err != nil {
		return err
	}
	if len(found.unreadable) > 0 {
		log.Printf("Backups: %d manifests cannot be read, so no old backup is removed", len(found.unreadable))
	}
	plan := planRetention(m.opts.Now(), m.opts.Retain, s.timing.UnfinishedAfter, found)
	expired := slices.Concat(plan.sets...)
	if len(expired) > 0 {
		// Off the record first: from then on they do not exist, and whatever an
		// interrupted deletion leaves is an unfinished backup.
		err = s.commit(ctx, slices.DeleteFunc(slices.Clone(found.complete), func(id string) bool { return slices.Contains(expired, id) }))
		if err != nil {
			return err
		}
	}
	for _, id := range append(expired, plan.unfinished...) {
		err = m.deleteBackup(ctx, id)
		if err != nil {
			return err
		}
	}
	if len(plan.sets) > 0 || len(found.complete) == 0 {
		return nil // the next backup knows which ones are left
	}
	oldest := found.manifest(found.complete[0])
	if oldest == nil {
		return nil // unreadable
	}
	return s.dropErasures(ctx, oldest)
}

// deleteBackup removes one that the owner record does not list.
func (m *Manager) deleteBackup(ctx context.Context, id string) error {
	s := m.opts.Session
	err := s.lease.renew(ctx)
	if err != nil {
		return err
	}
	// The manifest first, for whoever later finds the bucket without its record.
	err = s.bucket.delete(ctx, backupsKey+id+"/"+manifestName)
	if err != nil {
		return err
	}
	s.forget([]string{id})
	err = s.bucket.deleteTree(ctx, backupsKey+id+"/")
	if err != nil {
		return err
	}
	err = m.opts.Dir.ForgetBackups(id)
	if err != nil {
		return fmt.Errorf("forget a removed backup: %w", err)
	}
	log.Printf("Backups: removed old backup %s", id)
	return nil
}

func reportRemove(path string) {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Backups: could not remove %s: %v", path, err)
	}
}

// currentFull returns the full backup to build on, or "" when a new one is due:
// after a week, or once a differential has outgrown its base. The second rule
// matters for a new instance, whose first backup is almost empty. Without it
// every differential of the first week would copy everything again.
func currentFull(now time.Time, manifests []*Manifest) string {
	made := madeTimes(now, manifests)
	for _, full := range slices.Backward(manifests) {
		if full.Kind != Full {
			continue
		}
		last := manifests[len(manifests)-1]
		if now.Sub(made[full.ID]) > fullEvery || last.BaseID == full.ID && last.EventsBytes > full.EventsBytes {
			return ""
		}
		return full.ID
	}
	return ""
}
