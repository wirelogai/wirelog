package db

import (
	"fmt"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// ClickHouse reads a parameter twice: as a quoted text, and then as a value of
// its type. The driver escapes the quotes of that text but not its backslashes,
// and does nothing for the second reading.
//
//nolint:gochecknoglobals // tables
var (
	quotedText    = strings.NewReplacer(`\`, `\\`)
	stringValue   = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "\x00", `\0`)
	stringInArray = strings.NewReplacer(`\`, `\\`, `'`, `\'`)
)

// Param is the value of a {name:Type} placeholder in a ClickHouse query. Every
// value has to go through here, or some strings arrive as others.
func Param[T string | []string | int | int64 | uint32](name string, value T) driver.NamedValue {
	var text string
	switch v := any(value).(type) {
	case string:
		text = stringValue.Replace(v)
	case []string:
		quoted := make([]string, len(v))
		for i := range v {
			quoted[i] = "'" + stringInArray.Replace(v[i]) + "'"
		}
		text = "[" + strings.Join(quoted, ",") + "]"
	default:
		text = fmt.Sprint(v)
	}
	return driver.NamedValue{Name: name, Value: quotedText.Replace(text)}
}
