package backup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"wirelog/internal/instance"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

var (
	errNothingToRestore = errors.New("the bucket has no backup to restore")
	errNoRoom           = errors.New("the disk is too small for the backup")
	errBaseMissing      = errors.New("the full backup it is based on is missing or unreadable")
)

// Schema is what a restore must leave to the application.
type Schema interface {
	// Create makes the tables as they were when the backup was made, empty.
	// fill restores the rows of one table that exists already, for example to
	// find out how old the others must be.
	Create(ctx context.Context, ch driver.Conn, fill func(table string) error) error
	// Repair brings the restored databases up to date. It repeats every erasure
	// made at or after since: those SQLite knows, and those in recorded, which
	// has them as given to RecordErasure, by the name of their object.
	Repair(ctx context.Context, sqlitePath string, ch driver.Conn, since time.Time, recorded map[string][]byte) error
}

// repeatMargin covers a clock that moved back between the start of a backup and
// an erasure during it. Repeating an older erasure changes nothing.
const repeatMargin = 24 * time.Hour

// Failpoint is called at named steps. Production leaves it nil; tests use it to
// kill the process there.
type Failpoint func(name string)

func (f Failpoint) hit(name string) {
	if f != nil {
		f(name)
	}
}

// Newest returns the manifest of the newest backup. If that one cannot be used
// it says so, and never falls back to an older one on its own.
func (s *Session) Newest(ctx context.Context) (*Manifest, error) {
	found, err := s.look(ctx)
	if err != nil {
		return nil, err
	}
	if len(found.complete) == 0 {
		return nil, errNothingToRestore
	}
	id := found.complete[len(found.complete)-1]
	problem := found.unreadable[id]
	if problem != nil {
		return nil, problem
	}
	m := found.manifest(id)
	if m.Kind == Differential && found.manifest(m.BaseID) == nil {
		return nil, fmt.Errorf("backup %s: %w (%s)", id, errBaseMissing, m.BaseID)
	}
	return m, nil
}

// Restore fills this disk from a backup. The caller has already called
// dir.BeginRestore and started an empty ClickHouse. The restoring marker stays
// until everything, including the claim on the bucket, is done, so a crash at
// any point starts over. The disk never serves with the marker in place.
func (s *Session) Restore(ctx context.Context, m *Manifest, ch driver.Conn, schema Schema, fail Failpoint) error {
	events := &eventStore{conn: ch}
	version, err := events.version(ctx)
	if err != nil {
		return err
	}
	err = m.checkClickHouse(version)
	if err != nil {
		return err
	}
	began := time.Now()
	log.Printf("Restore: backup %s (%s, taken %s)", m.ID, m.Kind, m.StartedAt.Format(time.RFC3339))
	err = s.dir.PrepareTemp()
	if err != nil {
		return fmt.Errorf("prepare restore: %w", err)
	}
	err = s.download(ctx, m, events, schema, fail)
	if err != nil {
		return err
	}
	fail.hit("restore-after-events")
	recorded, err := s.erasuresSince(ctx, m)
	if err != nil {
		return fmt.Errorf("read erasures made after the backup: %w", err)
	}
	since, err := m.began()
	if err != nil {
		return err
	}
	err = schema.Repair(ctx, s.dir.SQLitePath(), ch, since.Add(-repeatMargin), recorded)
	if err != nil {
		return fmt.Errorf("repair the restored databases: %w", err)
	}
	err = s.dir.Create(m.InstanceID, m.ID)
	if err != nil {
		return fmt.Errorf("record the restored instance: %w", err)
	}
	fail.hit("restore-before-claim")
	err = s.Claim(ctx, m.InstanceID)
	if err != nil {
		return err
	}
	fail.hit("restore-before-finish")
	err = s.dir.FinishRestore()
	if err != nil {
		return fmt.Errorf("finish the restore: %w", err)
	}
	log.Printf("Restore: finished in %s, %d tables verified", time.Since(began).Round(time.Millisecond), len(m.Tables))
	return nil
}

// download fills both databases, within a time that follows from the size.
func (s *Session) download(ctx context.Context, m *Manifest, events *eventStore, schema Schema, fail Failpoint) error {
	size, err := s.checkEvents(ctx, m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, transferLimit(size), errTooSlow)
	defer cancel()
	// The small file first: a damaged one should fail before a long download.
	err = restoreSQLite(ctx, s.bucket, m, s.dir.TempDir(), s.dir.SQLitePath())
	if err != nil {
		return preferTooSlow(ctx, err)
	}
	fail.hit("restore-after-sqlite")
	return preferTooSlow(ctx, events.restore(ctx, m, schema))
}

func preferTooSlow(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errTooSlow) {
		return fmt.Errorf("%w: %w", errTooSlow, err)
	}
	return err
}

// checkEvents reads what ClickHouse is about to read, and refuses files that
// lead outside its directory, a base that is not ours, and more than fits. It
// returns the size of both databases.
func (s *Session) checkEvents(ctx context.Context, m *Manifest) (uint64, error) {
	list, err := s.eventsList(ctx, m.ID, m.BaseID)
	if err != nil {
		return 0, err
	}
	if m.BaseID != "" {
		_, err = s.eventsList(ctx, m.BaseID, "")
		if err != nil {
			return 0, err
		}
	}
	free, err := instance.Free(s.dir.TempDir())
	if err != nil {
		return 0, fmt.Errorf("prepare restore: %w", err)
	}
	need := list.bytes + uint64(m.SQLite.Bytes) //nolint:gosec // a manifest with a negative size is refused
	if need < list.bytes || need > free {
		return 0, fmt.Errorf("%w: it needs %d MB and %d MB are free", errNoRoom, need>>20, free>>20)
	}
	return need, nil
}

func (s *Session) eventsList(ctx context.Context, id, baseID string) (*fileList, error) {
	body, err := s.bucket.open(ctx, backupsKey+id+"/"+eventsDir+"/.backup")
	if err != nil {
		return nil, err
	}
	defer closeQuietly(body)
	list, err := readFileList(body)
	if err != nil {
		return nil, fmt.Errorf("backup %s: %w", id, err)
	}
	want := ""
	if baseID != "" {
		want = eventsTarget(baseID)
	}
	if list.base != want {
		return nil, fmt.Errorf("backup %s: %w: it names another base", id, errFileList)
	}
	return list, nil
}
