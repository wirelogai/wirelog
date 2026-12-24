package chserver

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func syncFilesystem(dir *os.File) error {
	err := unix.Syncfs(int(dir.Fd()))
	if err != nil {
		return fmt.Errorf("sync %s: %w", dir.Name(), err)
	}
	return nil
}
