package backup

import (
	"sync"
	"time"
)

// State is a one-word summary for people and monitors.
type State string

// The states a backup setup can be in.
const (
	// StateDisabled means no bucket is configured.
	StateDisabled State = "disabled"
	// StatePending means no backup exists yet and the first one is due.
	StatePending State = "pending"
	// StateOK means the newest backup is recent and the bucket answers.
	StateOK State = "ok"
	// StateFailing means the bucket cannot be used or the last attempt failed.
	StateFailing State = "failing"
	// StateLate means nothing failed, but the newest backup is too old.
	StateLate State = "late"
)

// lateFactor is how many intervals may pass before a backup counts as late.
const lateFactor = 2

// Status is safe to show to a signed-in admin. It never contains credentials.
type Status struct {
	LastSuccess time.Time `json:"last_success,omitzero"`
	NextAt      time.Time `json:"next_at,omitzero"`
	LastBackup  string    `json:"last_backup,omitempty"`
	LastKind    Kind      `json:"last_kind,omitempty"`
	Error       string    `json:"error,omitempty"`
	// Bucket is the host, bucket and prefix that hold the backups.
	Bucket  string `json:"bucket,omitempty"`
	State   State  `json:"state"`
	Running bool   `json:"running"`
}

type tracker struct {
	started   time.Time
	runErr    string
	bucketErr string
	status    Status
	interval  time.Duration
	mu        sync.Mutex
	enabled   bool
	// connected is set once this disk may write to the bucket.
	connected bool
	// begun is set once the running backup has stored the buffered events. Those
	// accepted later may be missing from it.
	begun bool
}

func (t *tracker) update(change func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	change()
}

func (t *tracker) snapshot() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.status
	out.Error = t.bucketErr
	if out.Error == "" {
		out.Error = t.runErr
	}
	switch {
	case !t.enabled:
		out.State = StateDisabled
	case out.Error != "":
		out.State = StateFailing
	case out.LastSuccess.IsZero() && time.Since(t.started) <= lateFactor*t.interval:
		out.State = StatePending
	case time.Since(out.LastSuccess) > lateFactor*t.interval:
		out.State = StateLate
	default:
		out.State = StateOK
	}
	return out
}
