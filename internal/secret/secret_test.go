package secret

import (
	"bytes"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnvReadsValueOrFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte("from file \n"), 0o600))

	got, err := Env("WL_TEST_SECRET")
	require.NoError(t, err)
	assert.Empty(t, got)

	t.Setenv("WL_TEST_SECRET_FILE", path)
	got, err = Env("WL_TEST_SECRET")
	require.NoError(t, err)
	assert.Equal(t, "from file ", got, "only the line ending is dropped")

	t.Setenv("WL_TEST_SECRET", "direct-value")
	_, err = Env("WL_TEST_SECRET")
	require.ErrorIs(t, err, errBothForms)
	assert.NotContains(t, err.Error(), "direct-value")

	t.Setenv("WL_TEST_SECRET_FILE", "")
	got, err = Env("WL_TEST_SECRET")
	require.NoError(t, err)
	assert.Equal(t, "direct-value", got)
}

func TestRedactorCoversLogOutput(t *testing.T) {
	var out bytes.Buffer
	r := NewRedactor("", "abc", "hunter2hunter2", "hunter2")
	logger := log.New(r.Writer(&out), "", 0)
	logger.Printf("a hunter2hunter2 b hunter2 c abc")
	assert.Equal(t, "a [redacted] b [redacted] c abc\n", out.String(), "values too short to be secrets stay")

	var none *Redactor
	assert.Equal(t, "x", none.String("x"))
}

func TestOutsideTextStaysInOneEntry(t *testing.T) {
	var out strings.Builder
	w := NewRedactor("topsecret").Writer(&out)
	n, err := io.WriteString(w, "host a\n2026/01/01 00:00:00 Ready \x1b[2J\r topsecret\n")
	require.NoError(t, err)
	assert.Equal(t, 49, n, "what was written, not what came out")
	assert.Equal(t, "host a\n\t2026/01/01 00:00:00 Ready  [2J  [redacted]\n", out.String())
	out.Reset()
	_, err = io.WriteString(w, strings.Repeat("x", 1<<20))
	require.NoError(t, err)
	assert.Less(t, out.Len(), maxEntry+10)
}
