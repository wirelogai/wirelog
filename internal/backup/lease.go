package backup

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"wirelog/internal/instance"
)

const (
	leaseAttempts = 4
	leasePoll     = 5 * time.Second
	// maxLeaseTTL bounds what the bucket can make us wait for.
	maxLeaseTTL = time.Hour
	maxHost     = 100
)

var (
	// ErrLeaseHeld means another container is using the bucket.
	ErrLeaseHeld = errors.New("another WireLog container is using this bucket")
	// ErrLeaseLost means another container took the bucket over.
	ErrLeaseLost = errors.New("another WireLog container took over this bucket")

	errLeaseContended = errors.New("the lease kept changing")
	errLeaseInvalid   = errors.New("lease.json is not valid")
	errNoLease        = errors.New("the bucket lease is not held")
)

type leaseDoc struct {
	Holder string `json:"holder"`
	Host   string `json:"host"`
	// Nonce makes every write differ. Some stores derive the ETag from the
	// content, so without it an old ETag would match again after a renewal.
	Nonce string `json:"nonce"`
	// Place tells a restart from a copy of the data directory.
	Place      string `json:"place,omitempty"`
	Format     int    `json:"format"`
	Epoch      int64  `json:"epoch"`
	TTLSeconds int64  `json:"ttl_seconds"`
	Released   bool   `json:"released"`
}

// lease keeps two containers from using one bucket. Every write is conditional
// on the version it read, and age is judged by the store's clock alone.
type lease struct {
	bucket *Bucket
	dir    *instance.Dir
	// lost is closed for good when another container holds the bucket, whoever
	// finds out: a heartbeat, a backup or an erasure.
	lost    chan struct{}
	lostErr error
	// renewed is when the last successful write began, by our clock.
	renewed time.Time
	etag    string
	host    string
	// term is new with every acquisition. The holder's records carry it.
	term  string
	ttl   time.Duration
	epoch int64
	mu    sync.Mutex
	held  bool
}

func newLease(bucket *Bucket, dir *instance.Dir, ttl time.Duration) *lease {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return &lease{bucket: bucket, dir: dir, ttl: ttl, host: host, lost: make(chan struct{})}
}

func (l *lease) read(ctx context.Context) (doc *leaseDoc, etag string, age time.Duration, err error) {
	obj, err := l.bucket.get(ctx, leaseKey)
	if err != nil {
		return nil, "", 0, err
	}
	doc = &leaseDoc{}
	err = json.Unmarshal(obj.body, doc)
	if err != nil || doc.Holder == "" || doc.Format != formatVersion {
		return nil, "", 0, errLeaseInvalid
	}
	doc.Host = clip(doc.Host, maxHost)
	return doc, obj.etag, obj.date.Sub(obj.modified), nil
}

// acquire takes a free, released or expired lease, or this disk's own. When it
// cannot tell its own from that of a copy, it watches for a sign of life first.
func (l *lease) acquire(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	watched := ""
	for attempt := 0; attempt < leaseAttempts; {
		doc, etag, age, err := l.read(ctx)
		if errors.Is(err, errNotFound) {
			doc, etag, err = nil, "", nil
		}
		if err != nil {
			return err
		}
		epoch := l.dir.LeaseEpoch()
		if doc != nil {
			var wait time.Duration
			wait, err = l.mayTake(doc, age, watched != "" && watched != etag)
			if err != nil {
				return err
			}
			if wait > 0 {
				if watched == "" {
					log.Printf("Backups: the bucket's claim carries this disk's ID, but was made elsewhere (host %s). "+
						"Watching for up to %s whether a copy of this data directory is running", doc.Host, wait.Round(time.Second))
				}
				watched = etag
				sleep(ctx, min(wait, leasePoll))
				continue
			}
			epoch = max(epoch, doc.Epoch)
		}
		attempt++
		// A stop must not interrupt this: the store might take the claim while we
		// think that there is none to release.
		err = l.write(context.WithoutCancel(ctx), epoch+1, etag, false)
		if err == nil {
			l.term = rand.Text()
		}
		if !errors.Is(err, errConditionFailed) {
			return err
		}
	}
	return errLeaseContended
}

// mayTake says whether the lease can be taken, now or after a wait. moved means
// that somebody renewed it while we waited.
func (l *lease) mayTake(doc *leaseDoc, age time.Duration, moved bool) (wait time.Duration, err error) {
	ttl := time.Duration(min(doc.TTLSeconds, int64(maxLeaseTTL/time.Second))) * time.Second
	if doc.Released || age >= ttl {
		return 0, nil
	}
	left := (ttl - age).Round(time.Second)
	if doc.Holder != l.dir.DiskID() {
		return 0, fmt.Errorf("%w (host %s). Stop it first. If it is gone, its claim ends in %s", ErrLeaseHeld, doc.Host, left)
	}
	// Our own ID with an epoch we never asked for, or renewed by somebody else: a
	// copy of this disk.
	if moved || l.dir.HasState() && doc.Epoch > l.dir.LeaseEpoch() {
		return 0, fmt.Errorf("%w: a copy of this data directory runs on host %s. If it is gone, its claim ends in %s", ErrLeaseHeld, doc.Host, left)
	}
	if doc.Place != "" && doc.Place == l.dir.Place() {
		return 0, nil
	}
	// A live holder renews several times in half its claim.
	return max(0, ttl/2-age), nil
}

// write stores the lease and records success. The epoch is noted on disk first,
// so a crash right after the write cannot make us mistake ourselves for a copy.
func (l *lease) write(ctx context.Context, epoch int64, etag string, released bool) error {
	err := l.dir.NoteEpoch(epoch)
	if err != nil {
		return fmt.Errorf("note lease epoch: %w", err)
	}
	body, err := json.Marshal(&leaseDoc{
		Format: formatVersion, Holder: l.dir.DiskID(), Host: l.host, Nonce: rand.Text(), Place: l.dir.Place(), Epoch: epoch,
		TTLSeconds: int64(max(l.ttl.Seconds(), 1)), Released: released,
	})
	if err != nil {
		return fmt.Errorf("encode lease: %w", err)
	}
	began := time.Now()
	var newETag string
	if etag == "" {
		newETag, err = l.bucket.putNew(ctx, leaseKey, body)
	} else {
		newETag, err = l.bucket.replace(ctx, leaseKey, etag, body)
	}
	if err != nil {
		return err
	}
	l.etag, l.epoch, l.renewed, l.held = newETag, epoch, began, !released
	return nil
}

// renew extends the lease. ErrLeaseLost is final and every later call returns
// it again; other errors are worth a retry.
func (l *lease) renew(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.updateLocked(ctx, false)
}

func (l *lease) updateLocked(ctx context.Context, released bool) error {
	if l.lostErr != nil {
		return l.lostErr
	}
	if !l.held {
		return errNoLease
	}
	etag := l.etag
	for range leaseAttempts {
		err := l.write(ctx, l.epoch, etag, released)
		if !errors.Is(err, errConditionFailed) && !errors.Is(err, errNotFound) {
			return err
		}
		// Either someone took over, or an earlier write of ours arrived although
		// its answer was lost, or the object was deleted by hand.
		doc, current, _, readErr := l.read(ctx)
		switch {
		case errors.Is(readErr, errNotFound):
			etag = ""
		case readErr != nil:
			return readErr
		case doc.Holder != l.dir.DiskID() || doc.Epoch != l.epoch:
			l.held = false
			l.lostErr = fmt.Errorf("%w (host %s)", ErrLeaseLost, doc.Host)
			close(l.lost)
			return l.lostErr
		default:
			etag = current
		}
	}
	return errLeaseContended
}

// release lets the next container start at once.
func (l *lease) release(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil
	}
	err := l.updateLocked(ctx, true)
	l.held = false
	return err
}

// whileHeld returns a context that also ends when the lease is found lost.
func (l *lease) whileHeld(ctx context.Context) (context.Context, context.CancelFunc) {
	held, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-l.lost:
			cancel()
		case <-held.Done():
		}
	}()
	return held, cancel
}

// taken reports whether the lease was acquired and not released.
func (l *lease) taken() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held
}

// fresh reports whether the lease is held and cannot have expired yet.
func (l *lease) fresh() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held && time.Since(l.renewed) < l.ttl
}
