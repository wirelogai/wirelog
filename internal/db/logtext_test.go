package db

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
)

func TestLogText_LeavesOutValues(t *testing.T) {
	refused := func(message string) string {
		return LogText(fmt.Errorf("query: %w", &clickhouse.Exception{Code: 62, Message: message}))
	}
	text := refused(`Syntax error at 'jane@example.com': SELECT 1 WHERE user_id = 'it\'s jane' AND x = 'cut off ja`)
	assert.NotContains(t, text, "jane")
	assert.NotContains(t, text, "cut off")
	assert.Contains(t, text, "Syntax error")
	assert.Contains(t, text, "user_id")
	assert.Less(t, len(refused(strings.Repeat("x", 10_000))), 700)

	other := errors.New("dial tcp: can't connect")
	assert.Equal(t, "dial tcp: can't connect", LogText(other))
	apostrophes := fmt.Errorf("find user's devices: %w", &clickhouse.Exception{Code: 6, Message: "Can't parse 'jane' as a date: it doesn't fit: ('a','jane''s',x='jane')"})
	assert.Equal(t, "find user's devices: code: 6, message: Can't parse '…' as a date: it doesn't fit: ('…','…',x='…')", LogText(apostrophes))
}
