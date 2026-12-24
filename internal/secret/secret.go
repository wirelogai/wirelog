// Package secret reads secrets from the environment and keeps them out of text
// that leaves the process.
package secret

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode"
)

const redacted = "[redacted]"

// minRedactLen keeps very short values from shredding unrelated text.
const minRedactLen = 4

// maxEntry bounds one log entry. A stack trace fits.
const maxEntry = 16 << 10

var errBothForms = errors.New("set the variable or its _FILE form, not both")

// Env returns the value of name, or the contents of the file that name_FILE
// points to. One trailing newline is dropped from a file. Unset returns "".
func Env(name string) (string, error) {
	value := os.Getenv(name)
	path := os.Getenv(name + "_FILE")
	if path == "" {
		return value, nil
	}
	if value != "" {
		return "", fmt.Errorf("%s: %w", name, errBothForms)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // the operator names this file
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r"), nil
}

// Redactor replaces known secret values with a fixed marker.
type Redactor struct {
	replacer *strings.Replacer
}

// NewRedactor builds a redactor for the given values. Empty and very short
// values are ignored.
func NewRedactor(values ...string) *Redactor {
	kept := make([]string, 0, len(values))
	for _, v := range values {
		if len(v) >= minRedactLen {
			kept = append(kept, v)
		}
	}
	// Longest first, so a secret that contains another is removed whole.
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })
	pairs := make([]string, 0, len(kept)*2)
	for _, v := range kept {
		pairs = append(pairs, v, redacted)
	}
	return &Redactor{replacer: strings.NewReplacer(pairs...)}
}

// String returns s without any known secret. A nil redactor returns s.
func (r *Redactor) String(s string) string {
	if r == nil {
		return s
	}
	return r.replacer.Replace(s)
}

// Writer returns a writer that redacts each write before passing it on, and keeps
// text from outside from passing for an entry of its own or driving a terminal.
// Callers must write whole entries, as the log package does.
func (r *Redactor) Writer(w io.Writer) io.Writer {
	return &redactingWriter{redactor: r, next: w}
}

// oneEntry indents further lines, drops control characters and bounds the length.
func oneEntry(text string) string {
	text = strings.TrimSuffix(text, "\n")
	if len(text) > maxEntry {
		text = text[:maxEntry] + "..."
	}
	return strings.ReplaceAll(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, text), "\n", "\n\t") + "\n"
}

type redactingWriter struct {
	redactor *Redactor
	next     io.Writer
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	_, err := io.WriteString(w.next, oneEntry(w.redactor.String(string(p))))
	if err != nil {
		return 0, fmt.Errorf("write redacted output: %w", err)
	}
	return len(p), nil
}
