//go:build race

package auth

// argonMemoryKB is small because the race detector makes the derivation take
// seconds, and every test that starts a server waits for it.
const argonMemoryKB = 64
