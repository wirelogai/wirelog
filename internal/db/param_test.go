package db

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every value must arrive as it is. The driver escapes quotes and nothing else.
func TestParam(t *testing.T) {
	dsn := os.Getenv("TEST_CLICKHOUSE_URL")
	if dsn == "" {
		dsn = "clickhouse://localhost:9000/default"
	}
	if dsn == "builtin" {
		t.Skip("the tests package covers this on the built-in server")
	}
	ch, err := ConnectClickHouse(t.Context(), dsn)
	if err != nil && os.Getenv("ALLOW_INTEGRATION_TEST_SKIP") == "1" {
		t.Skip(err)
	}
	require.NoError(t, err)
	defer ch.Close()

	awkward := []string{
		"", " ", "plain", "it's", `"quoted"`, `CORP\bob`, `CORP\nick`, `\x61lice`, `trailing\`, `trailing\\`, `\'`, `'\`, "tab\there",
		"new\nline", "return\rhere", "nul\x00here", "bell\a", `\N`, "NULL", "null", "[]", "']", "a','b", "{userID:String}", "ünï 🙂",
		"invalid \xff\xfe utf-8", "--", "/*", ";", "%", "$1", "?", strings.Repeat(`\'`, 1<<16),
	}
	for _, want := range awkward {
		var got string
		require.NoError(t, ch.QueryRow(t.Context(), "SELECT {value:String}", Param("value", want)).Scan(&got), "%q", want[:min(len(want), 40)])
		assert.Equal(t, want, got)
	}
	for _, want := range [][]string{{}, {""}, awkward} {
		var got []string
		require.NoError(t, ch.QueryRow(t.Context(), "SELECT {value:Array(String)}", Param("value", want)).Scan(&got))
		assert.Equal(t, want, got)
	}
	var days, bytes, millis int64
	require.NoError(t, ch.QueryRow(t.Context(), "SELECT toInt64({a:UInt32}), toInt64({b:UInt64}), {c:Int64}",
		Param("a", 30), Param("b", uint32(7)), Param("c", int64(-1))).Scan(&days, &bytes, &millis))
	assert.Equal(t, []int64{30, 7, -1}, []int64{days, bytes, millis})
}
