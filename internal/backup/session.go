package backup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"wirelog/internal/instance"
)

const (
	defaultLeaseTTL        = 5 * time.Minute
	defaultLeaseRenew      = time.Minute
	defaultReconnect       = 30 * time.Second
	fullEvery              = 7 * 24 * time.Hour
	defaultUnfinishedAfter = 24 * time.Hour

	contactAttempts = 3
	contactTimeout  = 4 * time.Second
	releaseTimeout  = 5 * time.Second
	contactWait     = time.Second
	readers         = 8
)

var (
	// ErrRefused wraps every start-up refusal found after the bucket came back.
	ErrRefused = errors.New("refusing to continue")

	errMixedInstances = errors.New("the bucket holds backups of more than one instance")
	errOwnerChanged   = errors.New("instance.json in the bucket was changed or removed while WireLog runs: restart WireLog")
	errCommitUnclear  = errors.New("the backup may or may not have been recorded")
	errOwnerRecord    = errors.New("instance.json in the bucket is not valid")
	errNoList         = errors.New("instance.json in the bucket does not list its backups, but there are finished ones")
)

// Timing holds the intervals that tests shorten. The zero value means defaults.
type Timing struct {
	LeaseTTL        time.Duration
	LeaseRenew      time.Duration
	Reconnect       time.Duration
	UnfinishedAfter time.Duration
}

func (t *Timing) setDefaults() {
	for _, d := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{
		{&t.LeaseTTL, defaultLeaseTTL},
		{&t.LeaseRenew, defaultLeaseRenew},
		{&t.Reconnect, defaultReconnect},
		{&t.UnfinishedAfter, defaultUnfinishedAfter},
	} {
		if *d.value <= 0 {
			*d.value = d.fallback
		}
	}
}

// contents is one reading of the bucket.
type contents struct {
	owner     *ownerDoc
	ownerETag string
	// unreadable maps complete backups to why their manifest cannot be used.
	unreadable map[string]error
	// manifests are the readable ones, oldest first.
	manifests []*Manifest
	// complete lists every backup that counts, with a readable manifest or not.
	complete   []string
	unfinished []string
}

func (c *contents) manifest(id string) *Manifest {
	for _, m := range c.manifests {
		if m.ID == id {
			return m
		}
	}
	return nil
}

func (c *contents) view() *instance.BucketView {
	v := &instance.BucketView{Kind: instance.BucketReached, Backups: c.complete}
	if c.owner != nil {
		v.InstanceID, v.ActiveDisk = c.owner.InstanceID, c.owner.ActiveDisk
	} else if len(c.manifests) > 0 {
		v.InstanceID = c.manifests[len(c.manifests)-1].InstanceID
	}
	return v
}

// Session is one disk's use of one bucket.
type Session struct {
	bucket *Bucket
	dir    *instance.Dir
	lease  *lease
	// cache keeps manifests, which never change once written.
	cache   map[string]*Manifest
	timing  Timing
	cacheMu sync.Mutex
}

// NewSession prepares to use a bucket. A nil bucket means backups are off.
func NewSession(bucket *Bucket, dir *instance.Dir, timing Timing) *Session {
	timing.setDefaults()
	s := &Session{bucket: bucket, dir: dir, timing: timing, cache: make(map[string]*Manifest)}
	if bucket != nil {
		s.lease = newLease(bucket, dir, timing.LeaseTTL)
	}
	return s
}

// Enter looks at the disk and the bucket and decides what to do. When the
// answer involves the bucket it is returned with the lease held, and the
// decision was made again after taking it. A refusal holds nothing.
func (s *Session) Enter(ctx context.Context) (instance.Decision, error) {
	disk := s.dir.View()
	if s.bucket == nil {
		return instance.Decide(disk, &instance.BucketView{Kind: instance.BucketNotConfigured}), nil
	}
	found, err := s.lookPatiently(ctx)
	if err != nil {
		return s.withoutBucket(disk, err)
	}
	decision := instance.Decide(disk, found.view())
	if decision.Action == instance.Refuse {
		return decision, nil
	}
	err = s.bucket.checkConditionalWrites(ctx, "probe-"+s.dir.DiskID())
	if err != nil {
		return s.withoutBucket(disk, err)
	}
	err = s.lease.acquire(ctx)
	if errors.Is(err, ErrLeaseHeld) {
		return instance.Decision{Action: instance.Refuse, Reason: err.Error()}, nil
	}
	if err != nil {
		return s.withoutBucket(disk, err)
	}
	for range leaseAttempts {
		found, err = s.look(ctx)
		if err != nil {
			break
		}
		decision = instance.Decide(disk, found.view())
		if decision.Action == instance.Refuse {
			s.Release(ctx)
			return decision, nil
		}
		if found.owner == nil {
			return decision, nil // Claim creates it, if nobody else does
		}
		// From here on nobody but us can change what the decision rests on.
		err = s.writeOwner(ctx, found.owner, found.ownerETag)
		if err == nil {
			return decision, nil
		}
		if !errors.Is(err, errConditionFailed) {
			break
		}
		err = errLeaseContended
	}
	s.Release(ctx)
	return s.withoutBucket(disk, err)
}

// InstanceID returns the ID the bucket carries, or "" if it names none. A new
// disk adopts it, so a bucket keeps one identity for life.
func (s *Session) InstanceID(ctx context.Context) (string, error) {
	if s.bucket == nil {
		return "", nil
	}
	found, err := s.look(ctx)
	if err != nil {
		return "", err
	}
	return found.view().InstanceID, nil
}

// Claim marks this disk as the live one. Every other disk of the instance
// counts as stale from then on.
func (s *Session) Claim(ctx context.Context, instanceID string) error {
	found, err := s.look(ctx)
	if err != nil {
		return err
	}
	now := s.bucket.Now()
	next := ownerDoc{
		InstanceID: instanceID, CreatedAt: now, Backups: found.complete,
		ActiveDisk: s.dir.DiskID(), ActiveSince: now,
	}
	if found.owner != nil {
		if found.owner.InstanceID != instanceID {
			return errMixedInstances
		}
		if found.owner.Term != s.lease.term {
			return errOwnerChanged
		}
		if found.owner.ActiveDisk == next.ActiveDisk {
			return nil
		}
		next.CreatedAt = found.owner.CreatedAt
	}
	err = s.lease.renew(ctx)
	if err != nil {
		return err
	}
	err = s.writeOwner(ctx, &next, found.ownerETag)
	if err != nil {
		return fmt.Errorf("claim the bucket: %w", err)
	}
	return nil
}

// Release gives the bucket up, so that a successor can start at once. It does so
// also when ctx has ended, which is the usual reason to call it.
func (s *Session) Release(ctx context.Context) {
	if s.lease == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	err := s.lease.release(ctx)
	if err != nil {
		log.Printf("Backups: could not release the bucket, a successor must wait for the claim to end: %v", err)
	}
}

// keepLease renews the lease, once there is one, until ctx ends. It returns
// ErrLeaseLost as soon as anything finds the lease lost. each gets the result of
// every renewal.
func (s *Session) keepLease(ctx context.Context, each func(error)) error {
	ticker := time.NewTicker(s.timing.LeaseRenew)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.lease.lost:
			return s.lease.renew(ctx)
		case <-ticker.C:
		}
		if !s.lease.taken() {
			continue
		}
		err := s.lease.renew(ctx)
		if ctx.Err() == nil && !errors.Is(err, ErrLeaseLost) {
			each(err)
		}
	}
}

// withoutBucket decides after the bucket failed. Contents that make no sense
// and a store that cannot keep two containers apart are refusals, not outages.
func (s *Session) withoutBucket(disk *instance.DiskView, err error) (instance.Decision, error) {
	if errors.Is(err, ErrNoConditionalWrites) || errors.Is(err, errMixedInstances) ||
		errors.Is(err, errOwnerRecord) || errors.Is(err, errNoList) || errors.Is(err, errLeaseInvalid) {
		return instance.Decision{Action: instance.Refuse, Reason: err.Error()}, nil
	}
	if !errors.Is(err, errUnreachable) && !errors.Is(err, errRejected) && !errors.Is(err, errLeaseContended) && !errors.Is(err, errTooLarge) {
		return instance.Decision{}, err
	}
	return instance.Decide(disk, &instance.BucketView{Kind: instance.BucketUnusable, Problem: err.Error()}), nil
}

// lookPatiently rides out a short hiccup at start-up, but gives up on a dead
// bucket within seconds: a disk with good data should not wait for it.
func (s *Session) lookPatiently(ctx context.Context) (*contents, error) {
	for attempt := 1; ; attempt++ {
		tryCtx, cancel := context.WithTimeout(ctx, contactTimeout)
		_, err := s.bucket.getUpTo(tryCtx, instanceKey, maxOwner)
		cancel()
		if !errors.Is(err, errUnreachable) {
			return s.look(ctx)
		}
		if attempt == contactAttempts {
			return nil, err
		}
		sleep(ctx, contactWait)
	}
}

// look reads the owner record and every manifest.
func (s *Session) look(ctx context.Context) (*contents, error) {
	found := &contents{unreadable: make(map[string]error)}
	var err error
	found.owner, found.ownerETag, err = s.readOwner(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.bucket.listDirs(ctx, backupsKey)
	if err != nil {
		return nil, err
	}
	names = slices.DeleteFunc(names, func(name string) bool { return !validID(name) })
	slices.Sort(names)
	if found.owner != nil && found.owner.Backups != nil {
		// Without the record, as after deleting it by hand, manifests decide.
		listed := func(name string) bool { return slices.Contains(found.owner.Backups, name) }
		for _, name := range names {
			if !listed(name) {
				found.unfinished = append(found.unfinished, name)
			}
		}
		names = slices.DeleteFunc(names, func(name string) bool { return !listed(name) })
	}
	err = s.readManifests(ctx, names, found)
	if err != nil {
		return nil, err
	}
	if found.owner != nil && found.owner.Backups == nil && len(found.complete) > 0 {
		return nil, fmt.Errorf("%w, such as %s", errNoList, found.complete[len(found.complete)-1])
	}
	instanceID := found.view().InstanceID
	for _, m := range found.manifests {
		if m.InstanceID != instanceID {
			return nil, errMixedInstances
		}
	}
	return found, nil
}

func (s *Session) readManifests(ctx context.Context, ids []string, found *contents) error {
	type result struct {
		manifest *Manifest
		err      error
	}
	results := make([]result, len(ids))
	limit := make(chan struct{}, readers)
	var wg sync.WaitGroup
	for i, id := range ids {
		limit <- struct{}{}
		wg.Go(func() {
			defer func() { <-limit }()
			m, err := s.readManifest(ctx, id)
			results[i] = result{m, err}
		})
	}
	wg.Wait()
	for i, id := range ids {
		m, err := results[i].manifest, results[i].err
		switch {
		case err == nil:
			found.manifests = append(found.manifests, m)
			found.complete = append(found.complete, id)
		case errors.Is(err, errNotFound):
			found.unfinished = append(found.unfinished, id)
		case errors.Is(err, errManifest), errors.Is(err, errNewerFormat):
			found.unreadable[id] = err
			found.complete = append(found.complete, id)
		default:
			return err
		}
	}
	return nil
}

func (s *Session) readManifest(ctx context.Context, id string) (*Manifest, error) {
	s.cacheMu.Lock()
	m := s.cache[id]
	s.cacheMu.Unlock()
	if m != nil {
		return m, nil
	}
	obj, err := s.bucket.getUpTo(ctx, backupsKey+id+"/"+manifestName, maxManifest)
	if errors.Is(err, errTooLarge) {
		return nil, fmt.Errorf("backup %s: %w: %w", id, errManifest, err)
	}
	if err != nil {
		return nil, err
	}
	m, err = parseManifest(id, obj.body)
	if err != nil {
		return nil, err
	}
	s.cacheMu.Lock()
	s.cache[id] = m
	s.cacheMu.Unlock()
	return m, nil
}

func (s *Session) forget(ids []string) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	for _, id := range ids {
		delete(s.cache, id)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
