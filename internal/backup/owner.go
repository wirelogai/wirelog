package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ownerDoc is instance.json in the bucket: whose data this is, which disk last
// went live with it, and which backups count.
//
// It is what keeps out a container that was paused, lost its claim and wakes up
// in the middle of a write. Each new holder of the lease stamps the record before
// it decides anything, and every change is conditional on the version read. So
// the late writer cannot add a backup, remove one, or name itself the owner. What
// it can still touch are directories that this record does not list.
type ownerDoc struct {
	CreatedAt   time.Time `json:"created_at"`
	ActiveSince time.Time `json:"active_since"`
	InstanceID  string    `json:"instance_id"`
	ActiveDisk  string    `json:"active_disk"`
	// Term names the acquisition of the lease that wrote this.
	Term string `json:"term"`
	// Nonce makes every version differ, as in the lease.
	Nonce string `json:"nonce"`
	// Backups lists the ones that exist. A directory that is not here is an
	// unfinished or a removed one. Without any list, as opposed to an empty one,
	// the record does not say, and WireLog refuses to guess.
	Backups []string `json:"backups"`
	Format  int      `json:"format"`
}

// writeOwner stores a version of the owner record as this holder's. An empty
// ETag means that there must be none yet. errCommitUnclear means that the write
// may have arrived, or may still arrive.
func (s *Session) writeOwner(ctx context.Context, owner *ownerDoc, etag string) error {
	next := *owner
	next.Format, next.Term, next.Nonce = formatVersion, s.lease.term, rand.Text()
	if next.Backups == nil {
		next.Backups = []string{}
	}
	body, err := json.Marshal(&next)
	if err != nil {
		return fmt.Errorf("encode owner record: %w", err)
	}
	if len(body) > maxOwner {
		return fmt.Errorf("write %s: %w", instanceKey, errTooLarge) // nobody could read it again
	}
	if etag == "" {
		_, err = s.bucket.putNew(ctx, instanceKey, body)
	} else {
		_, err = s.bucket.replace(ctx, instanceKey, etag, body)
	}
	if err == nil {
		return nil
	}
	// Our own write may have landed although its answer was lost.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), smallTimeout)
	defer cancel()
	obj, readErr := s.bucket.getUpTo(checkCtx, instanceKey, maxOwner)
	switch {
	case readErr == nil && bytes.Equal(obj.body, body):
		return nil
	case errors.Is(err, errRejected), readErr == nil && errors.Is(err, errConditionFailed):
		return err
	default:
		return fmt.Errorf("%w: %w", errCommitUnclear, err)
	}
}

// commit replaces the list of backups that count, if this is still the holder.
func (s *Session) commit(ctx context.Context, backups []string) error {
	err := s.lease.renew(ctx)
	if err != nil {
		return err
	}
	owner, etag, err := s.readOwner(ctx)
	if err != nil {
		return err
	}
	if owner == nil || owner.Term != s.lease.term {
		return errOwnerChanged
	}
	owner.Backups = backups
	return s.writeOwner(ctx, owner, etag)
}

// readOwner returns nil if there is no owner record.
func (s *Session) readOwner(ctx context.Context) (owner *ownerDoc, etag string, err error) {
	obj, err := s.bucket.getUpTo(ctx, instanceKey, maxOwner)
	if errors.Is(err, errNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	owner = &ownerDoc{}
	err = json.Unmarshal(obj.body, owner)
	if err != nil || !plausibleID(owner.InstanceID) || len(owner.ActiveDisk) > maxInstanceID || owner.Format != formatVersion {
		return nil, "", errOwnerRecord
	}
	return owner, obj.etag, nil
}
