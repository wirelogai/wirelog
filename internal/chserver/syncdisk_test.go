package chserver

import (
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

var errTestSync = errors.New("no space")

func TestDiskIsSyncedUntilTheServerEnds(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		done, syncs := make(chan struct{}), 0
		go syncDisk(dir, done, func(*os.File) error {
			syncs++
			return errTestSync // the next one may work
		})
		time.Sleep(3*syncEvery + time.Second)
		synctest.Wait()
		assert.Equal(t, 3, syncs)
		close(done)
		time.Sleep(3 * syncEvery)
		assert.Equal(t, 3, syncs)
	})
}
