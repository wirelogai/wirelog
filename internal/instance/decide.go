package instance

import (
	"fmt"
	"slices"
)

// DiskKind says what the data directory holds.
type DiskKind int

// The states a data directory can be in.
const (
	// DiskEmpty holds nothing, or only what a file system puts there.
	DiskEmpty DiskKind = iota
	// DiskInstance holds a WireLog instance.
	DiskInstance
	// DiskRestoring holds a restore that did not finish.
	DiskRestoring
	// DiskForeign holds files that are not WireLog's.
	DiskForeign
	// DiskDamaged claims to be an instance, but parts of it are missing.
	DiskDamaged
)

// BucketKind says what is known about the backup bucket.
type BucketKind int

// The states a bucket can be in, as seen from here.
const (
	// BucketNotConfigured means the operator set no bucket.
	BucketNotConfigured BucketKind = iota
	// BucketUnusable means it did not answer or refused the credentials.
	BucketUnusable
	// BucketReached means its contents are known.
	BucketReached
)

// Action is what to do at start-up.
type Action int

// The possible start-up actions.
const (
	// Refuse means exit and change nothing.
	Refuse Action = iota
	// Start means serve the data on this disk.
	Start
	// StartUnprotected means serve this disk while backups cannot run.
	StartUnprotected
	// Claim means serve this disk and mark the bucket as its own.
	Claim
	// Fresh means begin a new, empty instance.
	Fresh
	// Restore means bring the newest backup back, then serve it.
	Restore
)

// DiskView is what the decision needs to know about the data directory.
type DiskView struct {
	InstanceID string
	DiskID     string
	Problem    string
	// Known lists the backups this disk began or was restored from.
	Known []string
	Kind  DiskKind
}

// BucketView is what the decision needs to know about the bucket.
type BucketView struct {
	// InstanceID is empty when nothing in the bucket names an instance.
	InstanceID string
	// ActiveDisk is the disk that last went live on this bucket.
	ActiveDisk string
	Problem    string
	// Backups lists complete backups, oldest first.
	Backups []string
	Kind    BucketKind
}

// Decision is the outcome, with a reason written for the operator.
type Decision struct {
	Reason string
	Action Action
}

// Decide applies the start-up table. It is pure: it reads and writes nothing.
func Decide(disk *DiskView, bucket *BucketView) Decision {
	switch disk.Kind {
	case DiskInstance:
		return decideInstance(disk, bucket)
	case DiskEmpty:
		return decideEmpty(bucket)
	case DiskRestoring:
		return decideRestoring(bucket)
	case DiskDamaged:
		return refuse("the data directory is damaged: %s. Nothing was changed. "+
			"To restore from the bucket, start with an empty data directory", disk.Problem)
	case DiskForeign:
		return refuse("the data directory is not empty and is not a WireLog instance (%s). "+
			"Nothing was changed. Give WireLog its own empty directory", disk.Problem)
	default:
		return refuse("unknown data directory state %d", disk.Kind)
	}
}

func decideInstance(disk *DiskView, bucket *BucketView) Decision {
	switch bucket.Kind {
	case BucketNotConfigured:
		return Decision{Action: StartUnprotected, Reason: "no backup bucket is configured: losing this disk loses all data"}
	case BucketUnusable:
		return Decision{Action: StartUnprotected, Reason: "the backup bucket cannot be used: " + bucket.Problem}
	case BucketReached:
	}
	if bucket.InstanceID == "" && len(bucket.Backups) == 0 {
		return Decision{Action: Claim, Reason: "the bucket is empty: claiming it for this instance"}
	}
	if bucket.InstanceID != disk.InstanceID {
		return refuse("the bucket belongs to another WireLog instance (%s, this disk is %s). "+
			"Use a different bucket or prefix", bucket.InstanceID, disk.InstanceID)
	}
	if id := unknownNewer(disk.Known, bucket.Backups); id != "" {
		return refuse("this disk is stale: the bucket has backup %s, made by another copy of this instance. "+
			"To continue from the bucket, start with an empty data directory", id)
	}
	if bucket.ActiveDisk == "" {
		return Decision{Action: Claim, Reason: "the bucket holds this instance's backups but no owner: claiming it"}
	}
	if bucket.ActiveDisk != disk.DiskID {
		return refuse("this disk is stale: another disk (%s) took over this instance. "+
			"To continue from the bucket, start with an empty data directory. "+
			"To go back to this disk and abandon the other, delete instance.json from the bucket", bucket.ActiveDisk)
	}
	return Decision{Action: Start, Reason: "this disk and the bucket agree"}
}

// unknownNewer returns a complete backup that this disk neither made nor came
// from. Backups older than the oldest known one predate this disk.
func unknownNewer(known, backups []string) string {
	oldest := ""
	if len(known) > 0 {
		oldest = slices.Min(known)
	}
	for _, id := range slices.Backward(backups) {
		if id > oldest && !slices.Contains(known, id) {
			return id
		}
	}
	return ""
}

func decideEmpty(bucket *BucketView) Decision {
	switch bucket.Kind {
	case BucketNotConfigured:
		return Decision{Action: Fresh, Reason: "new instance without backups: losing this disk will lose all data"}
	case BucketUnusable:
		return refuse("the data directory is empty and the bucket cannot be used, so WireLog cannot tell "+
			"whether there is data to restore: %s", bucket.Problem)
	case BucketReached:
	}
	if len(bucket.Backups) == 0 {
		return Decision{Action: Fresh, Reason: "the bucket has no backups: starting a new instance"}
	}
	return Decision{Action: Restore, Reason: "empty data directory: restoring backup " + newest(bucket)}
}

// decideRestoring never discards the partial restore unless there is something
// to replace it with.
func decideRestoring(bucket *BucketView) Decision {
	switch bucket.Kind {
	case BucketNotConfigured:
		return refuse("a restore did not finish and no bucket is configured to finish it from")
	case BucketUnusable:
		return refuse("a restore did not finish and the bucket cannot be used: %s", bucket.Problem)
	case BucketReached:
	}
	if len(bucket.Backups) == 0 {
		return refuse("a restore did not finish and the bucket no longer has any backup")
	}
	return Decision{Action: Restore, Reason: "a restore did not finish: starting it again from backup " + newest(bucket)}
}

func newest(bucket *BucketView) string {
	return bucket.Backups[len(bucket.Backups)-1]
}

func refuse(format string, args ...any) Decision {
	return Decision{Action: Refuse, Reason: fmt.Sprintf(format, args...)}
}
