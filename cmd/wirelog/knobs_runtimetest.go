//go:build runtimetest

package main

import (
	"log"
	"os"
	"time"

	"wirelog/internal/backup"
)

func readDuration(name string) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Fatalf("%s: %v", name, err)
	}
	return d
}

func testTiming() backup.Timing {
	return backup.Timing{
		LeaseTTL: readDuration("WIRELOG_TEST_LEASE_TTL"), LeaseRenew: readDuration("WIRELOG_TEST_LEASE_RENEW"),
		Reconnect: readDuration("WIRELOG_TEST_RECONNECT"),
	}
}

// testFailpoint blocks forever at the step named by WIRELOG_TEST_FAILPOINT, so
// that a test can kill the container exactly there.
func testFailpoint() backup.Failpoint {
	wanted := os.Getenv("WIRELOG_TEST_FAILPOINT")
	return func(name string) {
		if name == wanted {
			log.Printf("FAILPOINT %s", name)
			select {}
		}
	}
}
