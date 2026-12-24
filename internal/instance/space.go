package instance

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"syscall"
	"time"
)

const (
	// spaceFloor is what ClickHouse needs to keep merging and SQLite to keep
	// writing. Small disks keep a tenth instead.
	spaceFloor = 1 << 30
	spaceShare = 10
	spaceEvery = 5 * time.Second
)

var errDiskFull = errors.New("the disk is nearly full")

// Space tells whether a disk has room for more events.
type Space struct {
	checked time.Time
	err     error
	// read is replaced in tests.
	read func(path string) (free, total uint64, err error)
	path string
	mu   sync.Mutex
}

// NewSpace watches the file system that holds path.
func NewSpace(path string) *Space { return &Space{path: path, read: diskSpace} }

// Check returns an error while the disk is nearly full. It looks at the disk
// every few seconds at most, so it can be called for every request.
func (s *Space) Check() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.checked) < spaceEvery {
		return s.err
	}
	s.checked = time.Now()
	before := s.err
	s.err = nil
	free, total, err := s.read(s.path)
	if err != nil {
		log.Printf("Disk space is unknown, events are still accepted: %v", err)
		return nil
	}
	if free < min(spaceFloor, total/spaceShare) {
		s.err = fmt.Errorf("%w: %d MB left", errDiskFull, free>>20)
	}
	if (s.err == nil) != (before == nil) {
		if s.err != nil {
			log.Printf("Refusing events: %v", s.err)
		} else {
			log.Print("Accepting events again: the disk has room")
		}
	}
	return s.err
}

// Free returns the space left on the file system that holds path.
func Free(path string) (uint64, error) {
	free, _, err := diskSpace(path)
	return free, err
}

// diskSpace returns the space left for unprivileged writes, and the size.
func diskSpace(path string) (free, total uint64, err error) {
	var stat syscall.Statfs_t
	err = syscall.Statfs(path, &stat)
	if err != nil {
		return 0, 0, fmt.Errorf("read free disk space: %w", err)
	}
	size := uint64(stat.Bsize) //nolint:gosec,unconvert,nolintlint // Bsize is signed on Linux only
	return stat.Bavail * size, stat.Blocks * size, nil
}
