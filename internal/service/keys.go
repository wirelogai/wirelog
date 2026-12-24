// Package service provides core business logic for users, projects, tokens, and event enrichment.
package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

const keyAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func generateKey(prefix string, length int) string {
	b := make([]byte, length)
	_, err := rand.Read(b)
	if err != nil {
		panic("crypto/rand failure: " + err.Error())
	}
	for i := range b {
		b[i] = keyAlphabet[b[i]%byte(len(keyAlphabet))]
	}
	return prefix + string(b)
}

// GeneratePublicKey generates a new public API key with the pk_ prefix.
func GeneratePublicKey() string { return generateKey("pk_", 24) }

// GenerateSecretKey generates a new secret API key with the sk_ prefix.
func GenerateSecretKey() string { return generateKey("sk_", 32) }

// GenerateAdminKey generates a new instance admin key with the ak_ prefix.
func GenerateAdminKey() string { return generateKey("ak_", 32) }

// GenerateAccessToken generates a new access token with the aat_ prefix.
func GenerateAccessToken() string { return generateKey("aat_", 40) }

// HashToken returns the SHA-256 hex digest of a raw token string.
func HashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// TokenPrefix returns the first 12 characters of a token for display purposes.
func TokenPrefix(token string) string {
	if len(token) > 12 {
		return token[:12]
	}
	return token
}
