package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An ignored filter gives an answer that looks filtered.
func TestStagesThatWouldBeIgnoredAreRefused(t *testing.T) {
	for _, q := range []string{
		`inspect * | where event_type = "signup" | last 1d`,
		`fields | where event_type = "signup"`,
		`users | depth 5`,
		`sessions | latest event_properties.theme`,
		`page_view | count | by _browser`,
		`funnel signup -> purchase | last 7d | count`,
		`formula count(purchase) / count(signup) | last 7d | sort value`,
		`choice landing | results signup | last 7d`,
		`choice landing | results signup | where user_id = "u1"`,
		`page_view | last 7d | last 30d | count`,
		`page_view | list | count`,
		`users | list | count by user.plan`,
		`paths from signup | by _platform, _browser`,
		`retention signup | by day, week`,
		`retention signup | by hour`,
		`lifecycle page_view | by quarter`,
		`lifecycle page_view | by _platform`,
		`choice landing | sum event_properties.amount`,
		`choice landing | count by day | by _platform`,
	} {
		_, err := Parse(q)
		require.ErrorIs(t, err, ErrStageNotUsed, q)
	}
	for _, q := range []string{
		`page_view | where _os = "iOS" | where _browser = "Safari" | last 7d | count by day | sort count | limit 5`,
		`choice landing | results signup | unit user_id | window 7d`,
		`user "u1" | last 7d | list | limit 5`,
	} {
		_, err := Parse(q)
		require.NoError(t, err, q)
	}

	parsed, err := Parse(`formula count(purchase) / count(signup) | last 7d | by _browser`)
	require.NoError(t, err)
	_, err = Compile(parsed, "", 0, 0)
	require.ErrorIs(t, err, ErrFormulaUnsupportedStage)
}

func TestEmptyNamesAreNotEveryEvent(t *testing.T) {
	for _, q := range []string{`"" | count`, `inspect ""`, `funnel "" -> signup`, `retention signup returning ""`, `choice landing | results ""`} {
		_, err := Parse(q)
		require.ErrorIs(t, err, ErrExpectedEvent, q)
	}
	for _, q := range []string{"retention signup returning any", "retention signup returning *"} {
		parsed, err := Parse(q)
		require.NoError(t, err)
		assert.Equal(t, &RetentionSource{StartEvent: "signup"}, parsed.Source, q)
	}
}

// People write "count by day" after a formula too.
func TestFormulaTakesCountBy(t *testing.T) {
	want, err := Parse("formula count(purchase) / count(signup) | last 7d | by day")
	require.NoError(t, err)
	got, err := Parse("formula count(purchase) / count(signup) | last 7d | count by day")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	for _, q := range []string{
		"formula count(purchase) / count(signup) | count",
		"formula count(purchase) / count(signup) | sum event_properties.amount by day",
		"formula count(purchase) / count(signup) | count by day | by day",
	} {
		_, err := Parse(q)
		require.ErrorIs(t, err, ErrStageNotUsed, q)
	}
}

func TestSortNamesTheColumnsItCanUse(t *testing.T) {
	for q, columns := range map[string]string{
		"page_view | count by day | sort event_type":                     "day, count",
		"page_view | last 7d | sort time asc":                            "count. To sort the events or users themselves, add list",
		"users | sort user_id desc":                                      "count",
		"users | count by user.plan | sort email":                        "user.plan, count",
		"sessions | count | sort session.duration":                       "count",
		"sessions | sort _browser":                                       "day, sessions, avg_duration, avg_events",
		"page_view | avg event_properties.ms by _os, week | sort nobody": "_os, week, average",
	} {
		parsed, err := Parse(q)
		require.NoError(t, err, q)
		_, err = Compile(parsed, "", 0, 0)
		require.ErrorIs(t, err, ErrInvalidSortField, q)
		require.ErrorContains(t, err, "can be sorted by "+columns, q)
	}
}
