package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	formatVersion = 1

	instanceKey  = "instance.json"
	leaseKey     = "lease.json"
	backupsKey   = "backups/"
	manifestName = "manifest.json"
	sqliteObject = "wirelog.db.gz"
	eventsDir    = "events"
	// claimName is the first object of an attempt. Only one can create it, so two
	// attempts never share a directory.
	claimName = "claimed"

	maxInstanceID = 64

	idLayout = "20060102T150405Z"
)

// Kind says whether a backup stands alone.
type Kind string

// The two kinds of backup.
const (
	Full         Kind = "full"
	Differential Kind = "differential"
)

var (
	errManifest      = errors.New("the manifest is not valid")
	errNewerFormat   = errors.New("the backup was written in a newer format: use a newer WireLog")
	errNewerDatabase = errors.New("the backup was made by a newer ClickHouse: use the same or a newer WireLog image")
	errVersion       = errors.New("unreadable ClickHouse version")

	idPattern = regexp.MustCompile(`^\d{8}T\d{6}Z$`)
)

// Manifest describes a backup. It is written after all the rest, and the backup
// exists once the owner record lists it.
type Manifest struct {
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	// Tables maps each table to its physical row count, before any merge or
	// deletion mask is applied.
	Tables            map[string]uint64 `json:"tables"`
	ID                string            `json:"id"`
	InstanceID        string            `json:"instance_id"`
	Kind              Kind              `json:"kind"`
	BaseID            string            `json:"base_id,omitempty"`
	WireLogVersion    string            `json:"wirelog_version"`
	ClickHouseVersion string            `json:"clickhouse_version"`
	SQLite            SQLiteFile        `json:"sqlite"`
	Format            int               `json:"format"`
	// EventsBytes is what this backup added to the bucket for events.
	EventsBytes uint64 `json:"events_bytes"`
}

// SQLiteFile describes the relational snapshot. The hash is of the database
// itself, not of its compressed form.
type SQLiteFile struct {
	SHA256          string `json:"sha256"`
	Bytes           int64  `json:"bytes"`
	CompressedBytes int64  `json:"compressed_bytes"`
}

func parseManifest(id string, raw []byte) (*Manifest, error) {
	// Read the format first: a newer one may not parse as ours.
	var version struct {
		Format int `json:"format"`
	}
	err := json.Unmarshal(raw, &version)
	if err != nil {
		return nil, fmt.Errorf("backup %s: %w: %w", id, errManifest, err)
	}
	if version.Format > formatVersion {
		return nil, fmt.Errorf("backup %s: %w", id, errNewerFormat)
	}
	var m Manifest
	err = json.Unmarshal(raw, &m)
	if err != nil {
		return nil, fmt.Errorf("backup %s: %w: %w", id, errManifest, err)
	}
	problem := m.problem(id)
	if problem != "" {
		return nil, fmt.Errorf("backup %s: %w: %s", id, errManifest, problem)
	}
	return &m, nil
}

func (m *Manifest) problem(id string) string {
	switch {
	case m.Format != formatVersion:
		return "unknown format " + strconv.Itoa(m.Format)
	case m.ID != id:
		return "it names backup " + strconv.Quote(m.ID)
	case !plausibleID(m.InstanceID):
		return "no instance ID"
	case m.Kind != Full && m.Kind != Differential:
		return "unknown kind"
	case m.Kind == Full && m.BaseID != "":
		return "a full backup with a base"
	case m.Kind == Differential && (!validID(m.BaseID) || m.BaseID >= m.ID):
		return "a differential without a valid base"
	case len(m.SQLite.SHA256) != 64, m.SQLite.Bytes <= 0, m.SQLite.CompressedBytes <= 0:
		return "no SQLite hash or size"
	case len(m.Tables) == 0:
		return "no table row counts"
	case m.StartedAt.IsZero():
		return "no start time"
	default:
		return ""
	}
}

// setID is the full backup this one belongs to.
func (m *Manifest) setID() string {
	if m.Kind == Differential {
		return m.BaseID
	}
	return m.ID
}

// nextID names a backup after the current time, and always after every backup
// that exists, so that names sort in the order the backups were made.
func nextID(now time.Time, existing []string) string {
	now = now.UTC().Truncate(time.Second)
	if len(existing) > 0 {
		last, err := idTime(slices.Max(existing))
		if err == nil && !now.After(last) {
			now = last.Add(time.Second)
		}
	}
	return now.Format(idLayout)
}

func plausibleID(instanceID string) bool {
	return instanceID != "" && len(instanceID) <= maxInstanceID
}

func validID(id string) bool {
	_, err := idTime(id)
	return err == nil && idPattern.MatchString(id)
}

func idTime(id string) (time.Time, error) {
	t, err := time.Parse(idLayout, id)
	if err != nil {
		return time.Time{}, fmt.Errorf("backup ID: %w", err)
	}
	return t, nil
}

// began is when the backup started. A clock that was ahead at the time must not
// hide what came after it, so the earlier of the two counts.
func (m *Manifest) began() (time.Time, error) {
	made, err := idTime(m.ID)
	if err != nil || m.StartedAt.After(made) {
		return made, err
	}
	return m.StartedAt, nil
}

// madeTimes dates the backups, oldest first, for deciding what is old. An ID runs
// ahead if the store's clock was ahead when it, or one before it, was made. Then
// the local clock counts, and in any case no backup is younger than the next.
func madeTimes(now time.Time, manifests []*Manifest) map[string]time.Time {
	made := make(map[string]time.Time, len(manifests))
	limit := now
	for _, m := range slices.Backward(manifests) {
		t, err := idTime(m.ID)
		if err != nil || t.After(limit) {
			t = limit
			if !m.StartedAt.IsZero() && m.StartedAt.Before(limit) {
				t = m.StartedAt
			}
		}
		made[m.ID], limit = t, t
	}
	return made
}

// checkClickHouse refuses to read a backup from a newer server.
func (m *Manifest) checkClickHouse(running string) error {
	theirs, err := parseVersion(m.ClickHouseVersion)
	if err != nil {
		return err
	}
	ours, err := parseVersion(running)
	if err != nil {
		return err
	}
	if slices.Compare(theirs, ours) > 0 {
		return fmt.Errorf("%w (backup %s, running %s)", errNewerDatabase, m.ClickHouseVersion, running)
	}
	return nil
}

func parseVersion(v string) ([]int, error) {
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("%w %q", errVersion, v)
		}
		out = append(out, n)
	}
	return out, nil
}
