package main

import (
	"log"
	"syscall"
)

// harden keeps the secrets in this process's environment and memory from other
// processes of the same user, which ClickHouse is, and from core dumps. The limit
// is final and passes on to ClickHouse.
func harden() {
	const prSetDumpable = 4
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0)
	if errno != 0 {
		log.Printf("Could not close this process to others: %v", errno)
	}
	err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{})
	if err != nil {
		log.Printf("Could not turn core dumps off: %v", err)
	}
}
