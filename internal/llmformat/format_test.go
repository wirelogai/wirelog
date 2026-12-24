package llmformat

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToMarkdownAggregate(t *testing.T) {
	input := FormatInput{
		Query:   `page_view | last 7d | count by country`,
		Columns: []string{"country", "count"},
		Rows: []map[string]any{
			{"country": "US", "count": 1500},
			{"country": "UK", "count": 800},
			{"country": "DE", "count": 450},
		},
		Total:       2750,
		ElapsedMs:   42,
		RowsScanned: 50000,
		Period:      "last 7 days",
		Mode:        "aggregate",
	}

	md := ToMarkdown(&input)

	assert.Contains(t, md, "# page_view")
	assert.Contains(t, md, "last 7 days")
	assert.Contains(t, md, "**Results:** 2,750")
	assert.Contains(t, md, "| country")
	assert.Contains(t, md, "| count")
	assert.Contains(t, md, "US")
	assert.Contains(t, md, "1,500")
	assert.Contains(t, md, "42ms")
	assert.Contains(t, md, "50,000 rows scanned")
}

func TestToMarkdownLatestAggregate(t *testing.T) {
	input := FormatInput{
		Query:   `theme_changed | latest event_properties.theme | count by last_value`,
		Columns: []string{"last_value", "count"},
		Rows: []map[string]any{
			{"last_value": "dark", "count": 12},
			{"last_value": "light", "count": 8},
		},
		Total:     20,
		ElapsedMs: 12,
		Mode:      "latest_aggregate",
	}

	md := ToMarkdown(&input)

	assert.Contains(t, md, "**Results:** 20")
	assert.Contains(t, md, "| last_value")
	assert.Contains(t, md, "dark")
}

func TestToMarkdownList(t *testing.T) {
	input := FormatInput{
		Query:   `error | last 1h | list`,
		Columns: []string{"event_type", "user_id", "time"},
		Rows: []map[string]any{
			{"event_type": "error", "user_id": "u1", "time": "2026-02-21T10:00:00Z"},
			{"event_type": "error", "user_id": "u2", "time": "2026-02-21T09:30:00Z"},
		},
		Total:     100,
		ElapsedMs: 15,
		Mode:      "list",
	}

	md := ToMarkdown(&input)

	assert.Contains(t, md, "**Showing:** 2 results of 100")
	assert.Contains(t, md, "u1")
	assert.Contains(t, md, "u2")
}

func TestToMarkdownListExactCount(t *testing.T) {
	input := FormatInput{
		Query:   `click | list`,
		Columns: []string{"event_type"},
		Rows: []map[string]any{
			{"event_type": "click"},
		},
		Total:     1,
		ElapsedMs: 5,
		Mode:      "list",
	}

	md := ToMarkdown(&input)
	assert.Contains(t, md, "**Showing:** 1 results")
	assert.NotContains(t, md, "of 1")
}

func TestToMarkdownEmpty(t *testing.T) {
	input := FormatInput{
		Query:     `nonexistent`,
		Columns:   []string{},
		Rows:      []map[string]any{},
		Total:     0,
		ElapsedMs: 3,
		Mode:      "aggregate",
	}

	md := ToMarkdown(&input)
	assert.Contains(t, md, "No results found")
}

func TestToMarkdownWildcardQuery(t *testing.T) {
	input := FormatInput{
		Query:     `* | where user_id = "u1" | last 7d | count`,
		Columns:   []string{"event_type", "count"},
		Rows:      []map[string]any{{"event_type": "click", "count": 5}},
		Total:     5,
		ElapsedMs: 2,
		Mode:      "aggregate",
	}

	md := ToMarkdown(&input)
	assert.Contains(t, md, "# All Events")
}

func TestToMarkdownLifecycle(t *testing.T) {
	input := FormatInput{
		Query:   `lifecycle page_view | last 12w | by week`,
		Columns: []string{"period", "status", "users"},
		Rows: []map[string]any{
			{"period": "2026-02-01", "status": "New", "users": 10},
		},
		ElapsedMs: 8,
		Mode:      "lifecycle",
	}
	md := ToMarkdown(&input)
	assert.Contains(t, md, "# Lifecycle")
	assert.Contains(t, md, "status")
}

func TestToMarkdownStickiness(t *testing.T) {
	input := FormatInput{
		Query:   `stickiness page_view | last 30d`,
		Columns: []string{"active_days", "users"},
		Rows: []map[string]any{
			{"active_days": 3, "users": 7},
		},
		ElapsedMs: 8,
		Mode:      "stickiness",
	}
	md := ToMarkdown(&input)
	assert.Contains(t, md, "# Stickiness")
	assert.Contains(t, md, "active_days")
}

func TestToJSON(t *testing.T) {
	input := FormatInput{
		Query:       `page_view | last 7d`,
		Columns:     []string{"country", "count"},
		Rows:        []map[string]any{{"country": "US", "count": 100}},
		Total:       100,
		ElapsedMs:   10,
		RowsScanned: 5000,
		Period:      "last 7 days",
		Mode:        "aggregate",
	}

	result := ToJSON(&input)
	assert.Equal(t, []string{"country", "count"}, result["columns"])
	assert.Equal(t, 100, result["total"])
	assert.Equal(t, int64(10), result["elapsed_ms"])
	assert.Equal(t, int64(5000), result["rows_scanned"])
	assert.Equal(t, "last 7 days", result["period"])
	assert.Equal(t, "aggregate", result["mode"])

	rows := result["rows"].([]map[string]any)
	require.Len(t, rows, 1)
	assert.Equal(t, "US", rows[0]["country"])
}

func TestToJSONIncludesMetadata(t *testing.T) {
	input := FormatInput{
		Query:       `funnel landing -> signup | last 7d`,
		Columns:     []string{"step", "users"},
		Rows:        []map[string]any{{"step": "landing", "users": 100}},
		Mode:        "funnel",
		FunnelSteps: []string{"landing", "signup"},
		Metadata:    map[string]any{"source": "dashboard"},
	}

	result := ToJSON(&input)
	metadata := result["metadata"].(map[string]any)
	assert.Equal(t, "dashboard", metadata["source"])
	assert.Equal(t, []string{"landing", "signup"}, metadata["funnel_steps"])
}

func TestToJSONMetadataFunnelStepsCollision(t *testing.T) {
	input := FormatInput{
		Query:       `funnel landing -> signup | last 7d`,
		Columns:     []string{"step", "users"},
		Rows:        []map[string]any{{"step": "landing", "users": 100}},
		Mode:        "funnel",
		FunnelSteps: []string{"landing", "signup"},
		Metadata:    map[string]any{"funnel_steps": []string{"custom"}},
	}

	result := ToJSON(&input)
	metadata := result["metadata"].(map[string]any)
	assert.Equal(t, []string{"custom"}, metadata["funnel_steps"])
}

func TestFormatNumberSmall(t *testing.T) {
	assert.Equal(t, "0", formatNumber(0))
	assert.Equal(t, "1", formatNumber(1))
	assert.Equal(t, "999", formatNumber(999))
}

func TestFormatNumberThousands(t *testing.T) {
	assert.Equal(t, "1,000", formatNumber(1000))
	assert.Equal(t, "10,000", formatNumber(10000))
	assert.Equal(t, "1,000,000", formatNumber(1000000))
}

func TestFormatNumberNegative(t *testing.T) {
	assert.Equal(t, "-1,000", formatNumber(-1000))
}

func TestFormatValueTypes(t *testing.T) {
	assert.Equal(t, "hello", formatValue("hello"))
	assert.Equal(t, "42", formatValue(float64(42)))
	assert.Equal(t, "3.14", formatValue(float64(3.14)))
	assert.Equal(t, "100", formatValue(int(100)))
	assert.Equal(t, "200", formatValue(int64(200)))
	assert.Equal(t, "300", formatValue(uint64(300)))
	assert.Empty(t, formatValue(nil))
}

func TestRenderMarkdownTable(t *testing.T) {
	columns := []string{"name", "value"}
	rows := []map[string]any{
		{"name": "foo", "value": "bar"},
		{"name": "longer_name", "value": "x"},
	}

	table := renderMarkdownTable(columns, rows)

	lines := strings.Split(strings.TrimRight(table, "\n"), "\n")
	require.Len(t, lines, 4) // header + separator + 2 data rows

	// Header line
	assert.Contains(t, lines[0], "name")
	assert.Contains(t, lines[0], "value")

	// Separator line
	assert.Contains(t, lines[1], "---")

	// Data rows
	assert.Contains(t, lines[2], "foo")
	assert.Contains(t, lines[3], "longer_name")
}

func TestToCSVBasic(t *testing.T) {
	input := FormatInput{
		Columns: []string{"country", "count"},
		Rows: []map[string]any{
			{"country": "US", "count": 1500},
			{"country": "UK", "count": 800},
		},
		Total: 2300,
		Mode:  "aggregate",
	}

	csv := ToCSV(&input)

	lines := strings.Split(strings.TrimRight(csv, "\n"), "\n")
	require.Len(t, lines, 3) // header + 2 data rows
	assert.Equal(t, "country,count", lines[0])
	assert.Equal(t, "US,1500", lines[1])
	assert.Equal(t, "UK,800", lines[2])
}

func TestToCSVEmpty(t *testing.T) {
	input := FormatInput{
		Columns: []string{},
		Rows:    []map[string]any{},
		Total:   0,
		Mode:    "aggregate",
	}

	csv := ToCSV(&input)
	assert.Empty(t, csv)
}

func TestToCSVNoRows(t *testing.T) {
	input := FormatInput{
		Columns: []string{"event_type", "count"},
		Rows:    []map[string]any{},
		Total:   0,
		Mode:    "aggregate",
	}

	csv := ToCSV(&input)
	assert.Equal(t, "event_type,count\n", csv)
}

func TestToCSVEscaping(t *testing.T) {
	input := FormatInput{
		Columns: []string{"name", "value"},
		Rows: []map[string]any{
			{"name": "has,comma", "value": "normal"},
			{"name": `has"quote`, "value": "also\nnewline"},
			{"name": "plain", "value": "plain"},
		},
		Total: 3,
		Mode:  "list",
	}

	csv := ToCSV(&input)
	assert.Contains(t, csv, `"has,comma"`)
	assert.Contains(t, csv, `"has""quote"`)
	assert.Contains(t, csv, "plain,plain")
}

func TestToCSVSingleColumn(t *testing.T) {
	input := FormatInput{
		Columns: []string{"event_type"},
		Rows: []map[string]any{
			{"event_type": "page_view"},
			{"event_type": "click"},
		},
		Total: 2,
		Mode:  "list",
	}

	csv := ToCSV(&input)

	lines := strings.Split(strings.TrimRight(csv, "\n"), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, "event_type", lines[0])
	assert.Equal(t, "page_view", lines[1])
	assert.Equal(t, "click", lines[2])
}

func TestCsvEscape(t *testing.T) {
	assert.Equal(t, "hello", csvEscape("hello"))
	assert.Equal(t, `"has,comma"`, csvEscape("has,comma"))
	assert.Equal(t, `"has""quote"`, csvEscape(`has"quote`))
	assert.Equal(t, `"has`+"\n"+`newline"`, csvEscape("has\nnewline"))
	assert.Empty(t, csvEscape(""))
}

func TestExtractTitle(t *testing.T) {
	tests := []struct {
		query    string
		expected string
	}{
		{`page_view | last 7d | count`, "page_view"},
		{`signup | last 7d`, "signup"},
		{`* | last 7d | count`, "All Events"},
		{`| last 7d | count`, "All Events"},
		{``, "All Events"},
	}

	for _, tt := range tests {
		result := extractTitle(tt.query)
		assert.Equal(t, tt.expected, result, "query: %s", tt.query)
	}
}

func TestCleanTimestamp(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"2026-02-24 19:00:00 +0000 UTC", "2026-02-24 19:00"},
		{"2026-02-23 00:00:00 +0000 UTC", "2026-02-23"},
		{"2026-02-24 19:30:00 +0000 UTC", "2026-02-24 19:30"},
		{"2026-02-24 19:30:45 +0000 UTC", "2026-02-24 19:30:45"},
		{"not-a-timestamp", "not-a-timestamp"},
		{"US", "US"},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.expected, cleanTimestamp(tc.input))
		})
	}
}

func TestFunnelAnswerSaysWhatLevelMeans(t *testing.T) {
	input := &FormatInput{Mode: "funnel", FunnelSteps: []string{"signup", "purchase"}, Columns: []string{"level", "users"}, Rows: []map[string]any{{"level": 1, "users": 6}}}
	assert.Contains(t, funnelMarkdown(input), "the furthest step they reached")
	assert.NotContains(t, defaultMarkdown(input), "furthest")
}

func TestTimesInAnswers(t *testing.T) {
	at := time.Date(2026, 2, 24, 19, 30, 45, 885e6, time.UTC)
	assert.Equal(t, "2026-02-24 19:30:45.885", formatValue(at))
	assert.Equal(t, "2026-02-24", formatValue(at.Truncate(24*time.Hour)))
	assert.Equal(t, "2026-02-24T19:30:45.885Z", csvFormatValue(at))
}

func TestMarkdownTextIsCut(t *testing.T) {
	assert.Equal(t, "short", MarkdownText("short"))
	assert.Equal(t, strings.Repeat("x", 120), MarkdownText(strings.Repeat("x", 120)))
	assert.Equal(t, strings.Repeat("x", 119)+"…", MarkdownText(strings.Repeat("x", 121)))
	assert.Empty(t, MarkdownText(""))
}

func TestRenderMarkdownTable_CapsColumnWidth(t *testing.T) {
	longURL := strings.Repeat("x", 200)
	rows := []map[string]any{
		{"landing_url": longURL, "count": 5},
	}
	table := renderMarkdownTable([]string{"landing_url", "count"}, rows)
	lines := strings.Split(table, "\n")
	require.NotEmpty(t, lines)
	// Each line should be capped -- no line should exceed maxMarkdownText + padding per column
	for _, line := range lines {
		if line == "" {
			continue
		}
		assert.LessOrEqual(t, len(line), maxMarkdownText+30, "line too wide: %s", line)
	}
	// The truncated value should appear with ellipsis
	assert.Contains(t, table, "…")
}
