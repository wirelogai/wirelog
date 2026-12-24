package chserver

import (
	"log"
	"os"
	"time"
)

// syncEvery is how often everything written is made to survive a power failure.
// ClickHouse removes the parts that a merge or a deletion replaced after
// old_parts_lifetime, which leaves time for a slow sync.
const syncEvery = 5 * time.Second

// syncDisk syncs the disk that holds dir until done is closed. One sync covers all
// files at once, however many a deletion wrote.
func syncDisk(dir string, done <-chan struct{}, syncOnce func(dir *os.File) error) {
	ticker := time.NewTicker(syncEvery)
	defer ticker.Stop()
	for failing := false; ; {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		err := syncDir(dir, syncOnce)
		if err != nil && !failing {
			log.Printf("The disk could not be synced, so a power failure now may damage recent data: %v", err)
		}
		failing = err != nil
	}
}

func syncDir(dir string, syncOnce func(dir *os.File) error) error {
	f, err := os.Open(dir) //nolint:gosec // our own data directory
	if err != nil {
		return err //nolint:wrapcheck // names the directory
	}
	defer f.Close()
	return syncOnce(f)
}
