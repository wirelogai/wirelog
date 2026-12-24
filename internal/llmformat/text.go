package llmformat

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Event names, property names and values come from whoever sends events, which on
// a website is every visitor. The functions here keep them text: they cannot add
// a cell, line, heading, link or image to Markdown, run as a spreadsheet
// formula, or reach a terminal as a control sequence.

// maxMarkdownText is where a value is cut, so that one long URL doesn't make
// every row of a table unreadable.
const maxMarkdownText = 120

// MarkdownText returns a stored value as one line of plain Markdown text.
func MarkdownText(s string) string {
	s = cleanLine(s)
	if len(s) > maxMarkdownText {
		cut := maxMarkdownText - 1
		for !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return escapeMarkdown(s)
}

// MarkdownCode returns a stored value as a Markdown code span.
func MarkdownCode(s string) string {
	return "`" + strings.ReplaceAll(cleanLine(s), "`", "'") + "`"
}

// A backslash is escaped too. Otherwise one at the end of a value would undo the
// escaping of the character after it.
//
//nolint:gochecknoglobals // constant after initialization
var markdownEscaper = strings.NewReplacer(`\`, `\\`, "|", `\|`, "`", "\\`", "[", `\[`, "<", `\<`)

func escapeMarkdown(s string) string { return markdownEscaper.Replace(s) }

// cleanLine is cleanText on one line.
func cleanLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, cleanText(s))
}

// cleanText removes control characters except newline and tab, the marks that
// change the direction of text, which can make a line read differently from what
// it says, and tag characters, which a person can't see but a model reads.
func cleanText(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r' || r == '\u2028' || r == '\u2029':
			return '\n'
		case unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r >= 0xE0000 && r <= 0xE007F:
			return -1
		}
		return r
	}, s)
}

var signedNumberRe = regexp.MustCompile(`^[+-]?\d+(\.\d+)?$`)

// csvText marks a value that a spreadsheet would run as a formula as text, with
// the apostrophe that spreadsheets use for it.
func csvText(s string) string {
	s = cleanText(s)
	start := strings.TrimSpace(s)
	if start == "" || signedNumberRe.MatchString(s) {
		return s
	}
	if first, _ := utf8.DecodeRuneInString(start); strings.ContainsRune("=+-@＝＋－＠", first) {
		return "'" + s
	}
	return s
}
