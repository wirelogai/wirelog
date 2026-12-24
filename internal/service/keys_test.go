package service

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratePublicKey(t *testing.T) {
	key := GeneratePublicKey()
	assert.True(t, strings.HasPrefix(key, "pk_"))
	assert.Len(t, key, 3+24) // prefix + 24 chars
}

func TestGenerateSecretKey(t *testing.T) {
	key := GenerateSecretKey()
	assert.True(t, strings.HasPrefix(key, "sk_"))
	assert.Len(t, key, 3+32)
}

func TestGenerateAccessToken(t *testing.T) {
	token := GenerateAccessToken()
	assert.True(t, strings.HasPrefix(token, "aat_"))
	assert.Len(t, token, 4+40)
}

func TestKeyCharset(t *testing.T) {
	for range 100 {
		key := GeneratePublicKey()
		body := key[3:] // strip prefix
		for _, c := range body {
			assert.True(t, (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'),
				"unexpected char %c in key %s", c, key)
		}
	}
}

func TestKeyUniqueness(t *testing.T) {
	seen := make(map[string]bool)
	for range 1000 {
		key := GeneratePublicKey()
		require.False(t, seen[key], "duplicate key generated: %s", key)
		seen[key] = true
	}
}

func TestHashTokenDeterministic(t *testing.T) {
	token := "aat_testtoken1234567890"
	h1 := HashToken(token)
	h2 := HashToken(token)
	assert.Equal(t, h1, h2)
	assert.Len(t, h1, 64) // SHA-256 hex
}

func TestHashTokenDifferentInputs(t *testing.T) {
	h1 := HashToken("token_a")
	h2 := HashToken("token_b")
	assert.NotEqual(t, h1, h2)
}

func TestTokenPrefix(t *testing.T) {
	assert.Equal(t, "aat_abcd1234", TokenPrefix("aat_abcd1234567890"))
	assert.Equal(t, "short", TokenPrefix("short"))
}

// The scans for published secrets, and the check of dashboards, each have their own
// copy of the pattern. All of them must recognize the keys that are made here.
func TestSecretScansRecognizeKeys(t *testing.T) {
	pattern := regexp.MustCompile("['`](\\\\b\\(.*aat_.*\\\\b)['`]")
	for _, file := range []string{".gitleaks.toml", "clients/python/publish.sh", "clients/typescript/publish.sh", "internal/dashboard/sync_validation.go"} {
		content, err := os.ReadFile(filepath.Join("..", "..", file))
		require.NoError(t, err)
		found := pattern.FindSubmatch(content)
		require.NotNil(t, found, file)
		scan := regexp.MustCompile(string(found[1]))
		for range 20 {
			for _, key := range []string{GenerateSecretKey(), GenerateAdminKey(), GenerateAccessToken()} {
				assert.Equal(t, key, scan.FindString("key: "+key+"\n"), file)
			}
			assert.Empty(t, scan.FindString(GeneratePublicKey()), "a public key is no secret")
		}
		assert.Empty(t, scan.FindString("task_completed_without_any_further_problems"), file)
	}
}
