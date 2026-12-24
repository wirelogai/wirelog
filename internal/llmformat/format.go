// Package llmformat renders query results as Markdown tables, JSON, or CSV
// for consumption by LLMs and API clients.
package llmformat

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// FormatInput contains the query result data and metadata to be formatted.
//
//nolint:govet // Field order keeps the public-ish formatter shape grouped by meaning.
type FormatInput struct {
	Query       string
	Period      string
	Mode        string
	Columns     []string
	Rows        []map[string]any
	FunnelSteps []string
	Metadata    map[string]any
	Total       int
	ElapsedMs   int64
	RowsScanned int64
}

// ToMarkdown renders the query results as a Markdown document.
func ToMarkdown(input *FormatInput) string {
	switch input.Mode {
	case "funnel":
		return funnelMarkdown(input)
	case "retention":
		return retentionMarkdown(input)
	case "path":
		return pathMarkdown(input)
	case "session":
		return sessionMarkdown(input)
	case "lifecycle":
		return lifecycleMarkdown(input)
	case "stickiness":
		return stickinessMarkdown(input)
	case "user":
		return userMarkdown(input)
	case "formula":
		return formulaMarkdown(input)
	case "fields":
		return fieldsMarkdown(input)
	case "inspect":
		return inspectMarkdown(input)
	default:
		return defaultMarkdown(input)
	}
}

// ToJSON returns the query results as a structured map suitable for JSON serialization.
func ToJSON(input *FormatInput) map[string]any {
	for _, row := range input.Rows {
		ClearNonFinite(row)
	}
	out := map[string]any{
		"columns":      input.Columns,
		"rows":         input.Rows,
		"total":        input.Total,
		"elapsed_ms":   input.ElapsedMs,
		"rows_scanned": input.RowsScanned,
		"period":       input.Period,
		"mode":         input.Mode,
	}
	metadata := make(map[string]any, len(input.Metadata)+1)
	maps.Copy(metadata, input.Metadata)
	if len(input.FunnelSteps) > 0 {
		if _, ok := metadata["funnel_steps"]; !ok {
			metadata["funnel_steps"] = input.FunnelSteps
		}
	}
	if len(metadata) > 0 {
		out["metadata"] = metadata
	}
	return out
}

// ClearNonFinite replaces the numbers in a row that JSON cannot hold, such as the
// result of a division by zero, with null. In a map of numbers it removes them.
func ClearNonFinite(row map[string]any) {
	for column, value := range row {
		switch value := value.(type) {
		case float64:
			if !finite(value) {
				row[column] = nil
			}
		case map[string]float64:
			maps.DeleteFunc(value, func(_ string, number float64) bool { return !finite(number) })
		}
	}
}

func finite(number float64) bool { return !math.IsNaN(number) && !math.IsInf(number, 0) }

// ToCSV renders the query results in CSV format.
func ToCSV(input *FormatInput) string {
	var b strings.Builder

	if len(input.Columns) == 0 {
		return ""
	}

	// Header row
	for i, col := range input.Columns {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(csvEscape(csvText(col)))
	}
	b.WriteByte('\n')

	// Data rows
	for _, row := range input.Rows {
		for i, col := range input.Columns {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(csvEscape(csvFormatValue(row[col])))
		}
		b.WriteByte('\n')
	}

	return b.String()
}

// --- Default (aggregate/list) ---

func defaultMarkdown(input *FormatInput) string {
	var b strings.Builder

	title := escapeMarkdown(cleanLine(extractTitle(input.Query)))
	fmt.Fprintf(&b, "# %s", title)
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n")

	if isAggregateMode(input.Mode) {
		fmt.Fprintf(&b, "**Results:** %s", formatNumber(input.Total))
	} else {
		fmt.Fprintf(&b, "**Showing:** %d results", len(input.Rows))
		if input.Total > len(input.Rows) {
			fmt.Fprintf(&b, " of %s", formatNumber(input.Total))
		}
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else if len(input.Rows) == 0 {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

func isAggregateMode(mode string) bool {
	return mode == "aggregate" || mode == "latest_aggregate"
}

// --- Funnel ---

func funnelMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Funnel")
	if len(input.FunnelSteps) > 0 {
		b.WriteString(": " + escapeMarkdown(cleanLine(strings.Join(input.FunnelSteps, " → "))))
	}
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString("Users by `level`, the furthest step they reached. Add up a level and all higher ones to get who reached it.\n\n")
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Retention ---

func retentionMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Retention")
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Paths ---

func pathMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Paths")
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Sessions ---

func sessionMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Sessions")
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Lifecycle ---

func lifecycleMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Lifecycle")
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Stickiness ---

func stickinessMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Stickiness")
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- User ---

func userMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# User Activity")
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "**Events:** %d\n\n", len(input.Rows))

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No events found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Formula ---

func formulaMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Formula")
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No results found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Fields ---

func fieldsMarkdown(input *FormatInput) string {
	var b strings.Builder
	b.WriteString("# Available Fields\n\n")

	if len(input.Rows) > 0 && len(input.Columns) > 0 {
		b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
	} else {
		b.WriteString("*No fields found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Inspect ---

func inspectMarkdown(input *FormatInput) string {
	var b strings.Builder

	// Split rows into summary and property rows.
	var summaryRows, propRows []map[string]any
	for _, row := range input.Rows {
		if fmt.Sprintf("%v", row["section"]) == "summary" {
			summaryRows = append(summaryRows, row)
		} else {
			propRows = append(propRows, row)
		}
	}

	// If there's no "section" column, this is the inspect-all (event type overview) format.
	hasSectionCol := slices.Contains(input.Columns, "section")

	if !hasSectionCol {
		// inspect * — event type overview
		b.WriteString("# Event Types")
		if input.Period != "" {
			fmt.Fprintf(&b, " — %s", input.Period)
		}
		b.WriteString("\n\n")
		if len(input.Rows) > 0 {
			b.WriteString(renderMarkdownTable(input.Columns, input.Rows))
		} else {
			b.WriteString("*No events found.*\n")
		}
		b.WriteString(footer(input))
		return b.String()
	}

	// inspect <event> — single event detail
	title := escapeMarkdown(cleanLine(extractTitle(input.Query)))
	fmt.Fprintf(&b, "# Inspect: %s", title)
	if input.Period != "" {
		fmt.Fprintf(&b, " — %s", input.Period)
	}
	b.WriteString("\n\n")

	// Summary section
	if len(summaryRows) > 0 {
		row := summaryRows[0]
		b.WriteString("## Summary\n")
		for _, key := range []string{"total_events", "unique_users", "first_seen", "last_seen"} {
			if v, ok := row[key]; ok && fmt.Sprintf("%v", v) != "" {
				fmt.Fprintf(&b, "- **%s:** %s\n", key, MarkdownText(formatValue(v)))
			}
		}
		b.WriteString("\n")
	}

	// Properties section
	if len(propRows) > 0 {
		b.WriteString("## Properties\n\n")
		propCols := []string{"property", "category", "coverage", "inferred_type", "top_values"}
		b.WriteString(renderMarkdownTable(propCols, propRows))
	} else {
		b.WriteString("*No custom properties found.*\n")
	}

	b.WriteString(footer(input))
	return b.String()
}

// --- Shared helpers ---

func footer(input *FormatInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n*%dms", input.ElapsedMs)
	if input.RowsScanned > 0 {
		scanned := min(input.RowsScanned, math.MaxInt)
		fmt.Fprintf(&b, " · %s rows scanned", formatNumber(int(scanned)))
	}
	b.WriteString("*\n")
	return b.String()
}

func extractTitle(query string) string {
	// Try to extract the event type from the query for a nice title
	q := strings.TrimSpace(query)

	// New syntax: bare event type at start
	parts := strings.SplitN(q, "|", 2)
	first := strings.TrimSpace(parts[0])

	if first == "*" || first == "" {
		return "All Events"
	}

	// Bare event type: just a single word like "signup"
	if !strings.Contains(first, " ") && !strings.Contains(first, "=") {
		return first
	}

	return "Query Results"
}

func renderMarkdownTable(columns []string, rows []map[string]any) string {
	table := make([][]string, 0, len(rows)+1)
	table = append(table, make([]string, len(columns)))
	widths := make([]int, len(columns))
	for i, col := range columns {
		table[0][i] = MarkdownText(col)
	}
	for _, row := range rows {
		cells := make([]string, len(columns))
		for i, col := range columns {
			cells[i] = MarkdownText(formatValue(row[col]))
		}
		table = append(table, cells)
	}
	for _, cells := range table {
		for i, cell := range cells {
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}

	var b strings.Builder
	for line, cells := range table {
		b.WriteString("|")
		for i, cell := range cells {
			fmt.Fprintf(&b, " %-*s |", widths[i], cell)
		}
		b.WriteString("\n")
		if line > 0 {
			continue
		}
		b.WriteString("|")
		for _, w := range widths {
			b.WriteString(strings.Repeat("-", w+2))
			b.WriteString("|")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func formatValue(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return fmt.Sprintf("%.2f", val)
	case int:
		return formatNumber(val)
	case int64:
		return groupDigits(strconv.FormatInt(val, 10))
	case uint64:
		return groupDigits(strconv.FormatUint(val, 10))
	case string:
		return cleanTimestamp(val)
	case time.Time:
		return cleanTimestamp(val.String())
	case map[string]string:
		return formatMap(val)
	case []string:
		return strings.Join(val, " → ")
	default:
		return fmt.Sprintf("%v", v)
	}
}

func formatMap(values map[string]string) string {
	parts := make([]string, 0, len(values))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		parts = append(parts, key+"="+values[key])
	}
	return strings.Join(parts, ", ")
}

var timestampRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}) (\d{2}:\d{2})(:\d{2}(?:\.\d+)?) \+0000 UTC$`)

// cleanTimestamp shortens a timestamp from ClickHouse: no zone, no seconds when
// they are zero, and no time at midnight. Any other text is returned as it is,
// because an event name or property can end the same way.
func cleanTimestamp(s string) string {
	match := timestampRe.FindStringSubmatch(s)
	if match == nil {
		return s
	}
	date, minutes, seconds := match[1], match[2], match[3]
	switch {
	case seconds != ":00":
		return date + " " + minutes + seconds
	case minutes != "00:00":
		return date + " " + minutes
	default:
		return date
	}
}

func csvFormatValue(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return fmt.Sprintf("%.2f", val)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case string:
		return csvText(val)
	case time.Time:
		return val.Format(time.RFC3339Nano)
	case map[string]string:
		return csvText(formatMap(val))
	default:
		return csvText(fmt.Sprintf("%v", v))
	}
}

func csvEscape(s string) string {
	if strings.ContainsAny(s, ",\"\n\r") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

func formatNumber(n int) string { return groupDigits(strconv.Itoa(n)) }

// groupDigits puts commas into a whole number.
func groupDigits(number string) string {
	digits := strings.TrimPrefix(number, "-")
	var b strings.Builder
	b.WriteString(number[:len(number)-len(digits)])
	for i := range len(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(digits[i])
	}
	return b.String()
}
