//go:build !race

package auth

// argonMemoryKB makes each guess at a password expensive; see RFC 9106, section 4.
const argonMemoryKB = 64 << 10
