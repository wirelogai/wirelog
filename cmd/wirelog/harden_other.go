//go:build !linux

package main

// harden does nothing here: the image runs Linux.
func harden() {}
