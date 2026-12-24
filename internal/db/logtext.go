package db

import (
	"errors"
	"regexp"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// maxLogText cuts the statement that ClickHouse repeats in an error.
const maxLogText = 600

// literalRe finds quoted text. An apostrophe after a letter, as in "doesn't", begins none.
var literalRe = regexp.MustCompile(`(^|\W)(?:'(?:[^'\\]|\\.)*'?)+`)

// LogText returns an error for the log. ClickHouse repeats the statement it
// refused, with the values in it, which may name a user who is erased later. So
// text in quotes is left out; ClickHouse's query_log has all of it for a week.
func LogText(err error) string {
	text := err.Error()
	if _, ok := errors.AsType[*clickhouse.Exception](err); !ok {
		return text
	}
	text = literalRe.ReplaceAllString(text, "$1'…'")
	if len(text) > maxLogText {
		text = text[:maxLogText] + "..."
	}
	return text
}
