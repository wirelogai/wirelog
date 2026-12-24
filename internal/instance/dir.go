// Package instance owns the data directory: who may use it, what it holds, and
// what to do with it at start-up.
package instance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const (
	stateFormat = 1

	lockName       = ".lock"
	stateName      = "instance.json"
	restoringName  = "restoring.json"
	sqliteName     = "wirelog.db"
	clickhouseName = "clickhouse"
	tmpName        = "tmp"
	tmpSuffix      = ".tmp"

	filePerm fs.FileMode = 0o600
	dirPerm  fs.FileMode = 0o700
)

var (
	// ErrInUse means another process holds the data directory.
	ErrInUse = errors.New("another WireLog process is using the data directory")

	errNotDirectory = errors.New("not a directory")
	errNewerState   = errors.New("written by a newer WireLog")
	errIncomplete   = errors.New("instance.json is incomplete")
	errNoState      = errors.New("the data directory holds no instance")
	errServed       = errors.New("this disk has already served data; refusing to wipe it")
)

// State is the content of instance.json.
type State struct {
	CreatedAt  time.Time `json:"created_at"`
	InstanceID string    `json:"instance_id"`
	DiskID     string    `json:"disk_id"`
	// KnownBackups lists backups this disk began or was restored from.
	KnownBackups []string `json:"known_backups"`
	Format       int      `json:"format"`
	// LeaseEpoch is the highest lease epoch this disk ever asked for.
	LeaseEpoch int64 `json:"lease_epoch"`
	// Initialized is set right before the disk first serves requests.
	Initialized bool `json:"initialized"`
}

type restoreMarker struct {
	StartedAt time.Time `json:"started_at"`
	DiskID    string    `json:"disk_id"`
	BackupID  string    `json:"backup_id"`
	Format    int       `json:"format"`
}

// Dir is a locked data directory.
type Dir struct {
	lock    *os.File
	state   *State
	root    string
	diskID  string
	problem string
	kind    DiskKind
	// epoch outlives a missing instance.json, so Create can record it.
	epoch int64
	mu    sync.Mutex
}

// Open inspects and locks the data directory. A directory with foreign files is
// reported through View and left exactly as it is, without even a lock file.
func Open(root string) (*Dir, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("data directory %s: %w", root, errNotDirectory)
	}
	d := &Dir{root: root}
	err = d.inspect()
	if err != nil {
		return nil, err
	}
	if d.kind == DiskForeign {
		return d, nil
	}
	err = d.acquireLock()
	if err != nil {
		return nil, err
	}
	// Whoever held the lock before us may have changed things.
	err = d.inspect()
	if err == nil {
		err = d.loadDiskID()
	}
	if err != nil {
		return nil, errors.Join(err, d.Close())
	}
	return d, nil
}

// Close releases the lock.
func (d *Dir) Close() error {
	if d.lock == nil {
		return nil
	}
	err := d.lock.Close()
	d.lock = nil
	if err != nil {
		return fmt.Errorf("release the data directory: %w", err)
	}
	return nil
}

// View returns what Decide needs.
func (d *Dir) View() *DiskView {
	d.mu.Lock()
	defer d.mu.Unlock()
	v := &DiskView{Kind: d.kind, DiskID: d.diskID, Problem: d.problem}
	if d.state != nil {
		v.InstanceID = d.state.InstanceID
		v.Known = slices.Clone(d.state.KnownBackups)
	}
	return v
}

// DiskID is random per data directory and survives restarts.
func (d *Dir) DiskID() string { return d.diskID }

func ignored(name string) bool {
	switch name {
	case lockName, "lost+found", stateName + tmpSuffix, restoringName + tmpSuffix:
		return true
	default:
		return false
	}
}

func summarize(names []string) string {
	const shown = 3
	if len(names) <= shown {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:shown], ", "), len(names)-shown)
}

// Place tells this directory on this running machine apart from a copy of it,
// which carries the same disk ID. It is a hash, and "" if it cannot be told.
func (d *Dir) Place() string {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	info, err := os.Stat(d.root)
	if err != nil {
		return ""
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %d %d", boot, stat.Dev, stat.Ino))
	return hex.EncodeToString(sum[:16])
}

// SQLitePath is where the relational database lives.
func (d *Dir) SQLitePath() string { return d.path(sqliteName) }

// ClickHousePath is ClickHouse's data directory.
func (d *Dir) ClickHousePath() string { return d.path(clickhouseName) }

// TempDir is scratch space on the same file system. PrepareTemp empties it.
func (d *Dir) TempDir() string { return d.path(tmpName) }

// PrepareTemp clears leftovers of an earlier run.
func (d *Dir) PrepareTemp() error {
	err := os.RemoveAll(d.TempDir())
	if err != nil {
		return fmt.Errorf("clear temporary directory: %w", err)
	}
	err = os.Mkdir(d.TempDir(), dirPerm)
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	return nil
}

// Create writes instance.json for a new or restored disk.
func (d *Dir) Create(instanceID string, knownBackups ...string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	next := &State{
		Format: stateFormat, InstanceID: instanceID, DiskID: d.diskID,
		CreatedAt: time.Now().UTC(), KnownBackups: knownBackups, LeaseEpoch: d.epoch,
	}
	err := d.saveLocked(next)
	if err != nil {
		return err
	}
	if d.kind == DiskEmpty {
		d.kind = DiskInstance
	}
	return nil
}

// BeginRestore records that a restore is running, then removes what an earlier
// one left. It touches nothing it does not own, and refuses if the disk ever
// served data.
func (d *Dir) BeginRestore(backupID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.kind != DiskEmpty && d.kind != DiskRestoring || d.state != nil && d.state.Initialized {
		return errServed
	}
	marker := &restoreMarker{Format: stateFormat, DiskID: d.diskID, BackupID: backupID, StartedAt: time.Now().UTC()}
	err := d.writeJSON(restoringName, marker)
	if err != nil {
		return err
	}
	d.kind, d.state = DiskRestoring, nil
	for _, name := range []string{
		stateName, clickhouseName, tmpName,
		sqliteName, sqliteName + "-wal", sqliteName + "-shm", sqliteName + "-journal",
	} {
		err = os.RemoveAll(d.path(name))
		if err != nil {
			return fmt.Errorf("remove partial restore: %w", err)
		}
	}
	return d.syncRoot()
}

// FinishRestore removes the marker. The disk is an instance from here on.
func (d *Dir) FinishRestore() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state == nil {
		return errNoState
	}
	err := os.Remove(d.path(restoringName))
	if err != nil {
		return fmt.Errorf("remove restoring marker: %w", err)
	}
	err = d.syncRoot()
	if err != nil {
		return err
	}
	d.kind = DiskInstance
	return nil
}

// Initialized reports whether the disk has served, so its databases must be whole.
func (d *Dir) Initialized() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state != nil && d.state.Initialized
}

// MarkInitialized records that the disk is about to serve. From then on a
// missing database file means damage, not a new instance.
func (d *Dir) MarkInitialized() error {
	return d.update(func(s *State) bool {
		changed := !s.Initialized
		s.Initialized = true
		return changed
	})
}

// NoteBackup records a backup before anything of it can be seen in the bucket.
func (d *Dir) NoteBackup(id string) error {
	return d.update(func(s *State) bool {
		if slices.Contains(s.KnownBackups, id) {
			return false
		}
		s.KnownBackups = append(s.KnownBackups, id)
		return true
	})
}

// ForgetBackups drops backups that are gone from the bucket.
func (d *Dir) ForgetBackups(ids ...string) error {
	return d.update(func(s *State) bool {
		before := len(s.KnownBackups)
		s.KnownBackups = slices.DeleteFunc(s.KnownBackups, func(id string) bool { return slices.Contains(ids, id) })
		return len(s.KnownBackups) != before
	})
}

// LeaseEpoch returns the highest epoch this disk asked for.
func (d *Dir) LeaseEpoch() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.epoch
}

// HasState reports whether instance.json exists.
func (d *Dir) HasState() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state != nil
}

// NoteEpoch records an epoch before asking the bucket for it. Before
// instance.json exists it is kept in memory until Create writes it.
func (d *Dir) NoteEpoch(epoch int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if epoch <= d.epoch {
		return nil
	}
	d.epoch = epoch
	if d.state == nil {
		return nil
	}
	next := *d.state
	next.LeaseEpoch = epoch
	return d.saveLocked(&next)
}

func (d *Dir) acquireLock() error {
	f, err := os.OpenFile(d.path(lockName), os.O_RDWR|os.O_CREATE, filePerm)
	if err != nil {
		return fmt.Errorf("open lock file (the data directory must be writable by uid %d): %w", os.Getuid(), err)
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		closeErr := f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errors.Join(ErrInUse, closeErr)
		}
		return errors.Join(fmt.Errorf("lock the data directory: %w", err), closeErr)
	}
	d.lock = f
	return nil
}

func (d *Dir) inspect() error {
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return fmt.Errorf("read data directory: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !ignored(e.Name()) {
			names = append(names, e.Name())
		}
	}
	d.state, d.problem = nil, ""
	hasState := slices.Contains(names, stateName)
	if hasState {
		loadErr := d.loadState()
		if loadErr != nil {
			d.kind, d.problem = DiskDamaged, loadErr.Error()
			return nil //nolint:nilerr // reported through the disk state, which refuses to start
		}
	}
	switch {
	case slices.Contains(names, restoringName):
		d.kind = DiskRestoring
		if hasState && d.state.Initialized {
			// The marker is removed before a disk serves, so the two together
			// mean the file system lost a write. Never wipe on that evidence.
			d.kind, d.problem = DiskDamaged, "it has served data but also has a restoring marker"
		}
	case hasState:
		d.kind = DiskInstance
		d.problem = d.missingParts(names)
		if d.problem != "" {
			d.kind = DiskDamaged
		}
	case len(names) == 0:
		d.kind = DiskEmpty
	default:
		d.kind, d.problem = DiskForeign, "found "+summarize(names)
	}
	return nil
}

func (d *Dir) missingParts(names []string) string {
	if !d.state.Initialized {
		return ""
	}
	for _, name := range []string{sqliteName, clickhouseName} {
		if !slices.Contains(names, name) {
			return name + " is missing"
		}
	}
	// A database would start on these as if it were new.
	info, err := os.Stat(d.path(sqliteName))
	if err == nil && info.Size() == 0 {
		return sqliteName + " is empty"
	}
	inside, err := os.ReadDir(d.path(clickhouseName))
	if err == nil && len(inside) == 0 {
		return clickhouseName + " is empty"
	}
	return ""
}

func (d *Dir) loadState() error {
	raw, err := os.ReadFile(d.path(stateName))
	if err != nil {
		return fmt.Errorf("read instance.json: %w", err)
	}
	var s State
	err = json.Unmarshal(raw, &s)
	if err != nil {
		return fmt.Errorf("parse instance.json: %w", err)
	}
	if s.Format > stateFormat {
		return fmt.Errorf("instance.json: %w", errNewerState)
	}
	if s.InstanceID == "" || s.DiskID == "" {
		return errIncomplete
	}
	d.state = &s
	d.epoch = s.LeaseEpoch
	return nil
}

// loadDiskID finds this disk's random ID. Until instance.json exists it lives
// in the lock file, so a start that crashed early still recognizes its own lease.
func (d *Dir) loadDiskID() error {
	if d.state != nil {
		d.diskID = d.state.DiskID
		return nil
	}
	raw, err := io.ReadAll(d.lock)
	if err != nil {
		return fmt.Errorf("read lock file: %w", err)
	}
	id, parseErr := uuid.Parse(strings.TrimSpace(string(raw)))
	if parseErr == nil {
		d.diskID = id.String()
		return nil
	}
	d.diskID = uuid.NewString()
	err = d.lock.Truncate(0)
	if err != nil {
		return fmt.Errorf("reset lock file: %w", err)
	}
	_, err = d.lock.WriteAt([]byte(d.diskID+"\n"), 0)
	if err != nil {
		return fmt.Errorf("write lock file: %w", err)
	}
	err = d.lock.Sync()
	if err != nil {
		return fmt.Errorf("sync lock file: %w", err)
	}
	return nil
}

func (d *Dir) path(name string) string { return filepath.Join(d.root, name) }

func (d *Dir) update(change func(*State) bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state == nil {
		return errNoState
	}
	next := *d.state
	next.KnownBackups = slices.Clone(d.state.KnownBackups)
	if !change(&next) {
		return nil
	}
	return d.saveLocked(&next)
}

func (d *Dir) saveLocked(next *State) error {
	err := d.writeJSON(stateName, next)
	if err != nil {
		return err
	}
	d.state = next
	return nil
}

// writeJSON replaces a file so that a crash leaves the old or the new content.
func (d *Dir) writeJSON(name string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", name, err)
	}
	tmp := d.path(name + tmpSuffix)
	err = writeSynced(tmp, append(raw, '\n'))
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	err = os.Rename(tmp, d.path(name))
	if err != nil {
		return fmt.Errorf("replace %s: %w", name, err)
	}
	return d.syncRoot()
}

func writeSynced(path string, raw []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, filePerm) //nolint:gosec // path is inside the data directory
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

func (d *Dir) syncRoot() error {
	f, err := os.Open(d.root)
	if err != nil {
		return fmt.Errorf("open data directory: %w", err)
	}
	err = errors.Join(f.Sync(), f.Close())
	if err != nil {
		return fmt.Errorf("sync data directory: %w", err)
	}
	return nil
}
