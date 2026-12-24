package handler

import (
	"testing"

	"wirelog/internal/llmformat"
	"wirelog/internal/query"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClickHouseSettingsApplyConcreteEventHint(t *testing.T) {
	settings := clickHouseSettings(&query.CompiledQuery{
		Hints: query.ExecutionHints{DisableSkipIndexesUnderFinal: true},
	})

	assert.Equal(t, 30, settings["max_execution_time"])
	assert.Equal(t, 0, settings["use_skip_indexes_if_final"])
}

func TestClickHouseSettingsKeepSkipIndexesByDefault(t *testing.T) {
	settings := clickHouseSettings(&query.CompiledQuery{})

	assert.Equal(t, 30, settings["max_execution_time"])
	assert.NotContains(t, settings, "use_skip_indexes_if_final")
}

func TestWithCanonicalMetricFields_Count(t *testing.T) {
	in := &llmformat.FormatInput{
		Mode:    "aggregate",
		Columns: []string{"count"},
		Rows: []map[string]any{
			{"count": float64(3)},
		},
	}

	out := withCanonicalMetricFields(in)
	require.NotNil(t, out)
	assert.Equal(t, []string{"count"}, out.Columns)
	require.Len(t, out.Rows, 1)
	assert.InDelta(t, float64(3), out.Rows[0]["count"], 0)
	assert.InDelta(t, float64(3), out.Rows[0]["value"], 0)
	assert.Equal(t, "count", out.Rows[0]["metric"])
}

func TestWithCanonicalMetricFields_UniqueGrouped(t *testing.T) {
	in := &llmformat.FormatInput{
		Mode:    "aggregate",
		Columns: []string{"day", "unique_count"},
		Rows: []map[string]any{
			{"day": "2026-02-01", "unique_count": float64(2)},
		},
	}

	out := withCanonicalMetricFields(in)
	require.NotNil(t, out)
	require.Len(t, out.Rows, 1)
	assert.Equal(t, "2026-02-01", out.Rows[0]["day"])
	assert.InDelta(t, float64(2), out.Rows[0]["unique_count"], 0)
	assert.InDelta(t, float64(2), out.Rows[0]["value"], 0)
	assert.Equal(t, "unique", out.Rows[0]["metric"])
}

func TestWithCanonicalMetricFields_Formula(t *testing.T) {
	in := &llmformat.FormatInput{
		Mode:    "formula",
		Columns: []string{"day", "m0", "m1", "value"},
		Rows: []map[string]any{
			{"day": "2026-02-01", "m0": float64(10), "m1": float64(20), "value": float64(0.5)},
		},
	}

	out := withCanonicalMetricFields(in)
	require.NotNil(t, out)
	assert.Equal(t, []string{"day", "value"}, out.Columns)
	require.Len(t, out.Rows, 1)
	assert.Equal(t, "2026-02-01", out.Rows[0]["day"])
	assert.InDelta(t, float64(0.5), out.Rows[0]["value"], 0)
	assert.Equal(t, "formula", out.Rows[0]["metric"])
	assert.NotContains(t, out.Rows[0], "m0")
	assert.NotContains(t, out.Rows[0], "m1")
}

func TestWithCanonicalMetricFields_MultiMetricUnchanged(t *testing.T) {
	in := &llmformat.FormatInput{
		Mode:    "session",
		Columns: []string{"sessions", "avg_duration", "avg_events"},
		Rows: []map[string]any{
			{"sessions": float64(10), "avg_duration": float64(30), "avg_events": float64(2)},
		},
	}

	out := withCanonicalMetricFields(in)
	assert.Same(t, in, out)
	assert.NotContains(t, out.Rows[0], "metric")
	assert.NotContains(t, out.Rows[0], "value")
}
