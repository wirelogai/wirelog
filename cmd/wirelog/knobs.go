//go:build !runtimetest

package main

import "wirelog/internal/backup"

// testTiming returns no overrides: only test builds can shorten a lease.
func testTiming() backup.Timing { return backup.Timing{} }

// testFailpoint returns no failpoint: only test builds have them.
func testFailpoint() backup.Failpoint { return nil }
