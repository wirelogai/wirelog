//go:build !linux

package chserver

import "os"

// syncFilesystem does nothing where only development happens.
func syncFilesystem(*os.File) error { return nil }
