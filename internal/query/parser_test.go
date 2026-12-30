package query

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse_MalformedQueriesReturnErrors(t *testing.T) {
	t.Parallel()

	for _, input := range []string{
		"* | where",
		"* | sort",
		"* | by",
		"* | count by",
		`signup | where "a".`,
		"formula count(a,",
	} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			assert.NotPanics(t, func() {
				_, err := Parse(input)
				require.Error(t, err)
			})
		})
	}
}

func TestQueryLimits(t *testing.T) {
	list := func(n int, item, separator string) string {
		return strings.TrimSuffix(strings.Repeat(item+separator, n), separator)
	}
	for name, test := range map[string]struct {
		query func(n int) string
		limit int
	}{
		"funnel steps":    {func(n int) string { return "funnel " + list(n, "a", " -> ") }, maxFunnelSteps},
		"funnel excludes": {func(n int) string { return "funnel a -> b exclude " + list(n, "c", ", ") }, maxFunnelExclude},
		"formula terms":   {func(n int) string { return "formula " + list(n, "count(a)", " + ") }, maxFormulaTerms},
		"count by":        {func(n int) string { return "a | count by " + list(n, "_os", ", ") }, maxGroupFields},
		"by":              {func(n int) string { return "funnel a -> b | by " + list(n, "_os", ", ") }, maxGroupFields},
		"in":              {func(n int) string { return "a | where _os in (" + list(n, `"x"`, ", ") + ")" }, maxListValues},
		"not in":          {func(n int) string { return "a | where _os not in [" + list(n, `"x"`, ", ") + "]" }, maxListValues},
		"path depth":      {func(n int) string { return "paths from a | depth " + strconv.Itoa(n) }, maxPathDepth},
	} {
		t.Run(name, func(t *testing.T) {
			q, err := Parse(test.query(test.limit))
			require.NoError(t, err)
			_, err = Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			_, err = Parse(test.query(test.limit + 1))
			require.ErrorIs(t, err, ErrTooLarge)
			assert.Contains(t, err.Error(), strconv.Itoa(test.limit), "the error names the limit")
		})
	}
}

func TestQueryTextAndSQLAreBounded(t *testing.T) {
	_, err := Parse("a | where _os = \"" + strings.Repeat("x", maxQueryBytes) + `"`)
	require.ErrorIs(t, err, ErrTooLarge)

	// Quotes and backslashes are written twice in SQL, and 1e308 with 309 digits.
	q, err := Parse(strings.TrimSuffix("a | where "+strings.Repeat(`_ip > "1e308" and `, 7000), " and "))
	require.NoError(t, err)
	_, err = Compile(q, "test-id", 100, 0)
	require.ErrorIs(t, err, ErrTooLarge)
}

func TestLongDurationsAreRefused(t *testing.T) {
	for _, duration := range []string{"2609w", "18251d", "99999999999999999w", "99999999999999999999999d"} {
		for _, text := range []string{"a | last " + duration, "funnel a -> b | window " + duration, "paths from a | window " + duration} {
			q, err := Parse(text)
			require.NoError(t, err)
			_, err = Compile(q, "test-id", 100, 0)
			require.ErrorIs(t, err, ErrDurationTooLong, text)
		}
	}
	q, err := Parse("a | last 18250d")
	require.NoError(t, err)
	_, err = Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
}

func TestParse_WhereNestingLimit(t *testing.T) {
	t.Parallel()

	accepted := "* | where " + strings.Repeat("(", maxWhereNesting) + `_browser = "Chrome"` + strings.Repeat(")", maxWhereNesting)
	_, err := Parse(accepted)
	require.NoError(t, err)

	rejected := "* | where " + strings.Repeat("(", maxWhereNesting+1) + `_browser = "Chrome"` + strings.Repeat(")", maxWhereNesting+1)
	_, err = Parse(rejected)
	require.ErrorIs(t, err, ErrWhereNesting)
}

// --- Parser tests ---

func TestParse_BareEventType(t *testing.T) {
	q, err := Parse("signup | last 30d | count")
	require.NoError(t, err)

	src, ok := q.Source.(*EventSource)
	require.True(t, ok)
	assert.Equal(t, "signup", src.EventType)
	assert.Len(t, q.Stages, 2) // TimeRange + Aggregate
}

func TestParse_BareEventTypeWithSpecialChars(t *testing.T) {
	q, err := Parse("checkout:started | last 1d | count")
	require.NoError(t, err)

	src, ok := q.Source.(*EventSource)
	require.True(t, ok)
	assert.Equal(t, "checkout:started", src.EventType)
	assert.Len(t, q.Stages, 2)
}

func TestParse_QuotedEventSource(t *testing.T) {
	q, err := Parse(`"landing/cta.click" | last 1d | count`)
	require.NoError(t, err)

	src, ok := q.Source.(*EventSource)
	require.True(t, ok)
	assert.Equal(t, "landing/cta.click", src.EventType)
	assert.Len(t, q.Stages, 2)
}

func TestParse_Wildcard(t *testing.T) {
	q, err := Parse("* | last 7d | count by event_type")
	require.NoError(t, err)

	src, ok := q.Source.(*EventSource)
	require.True(t, ok)
	assert.Empty(t, src.EventType)

	var agg *AggregateStage
	for _, s := range q.Stages {
		if a, ok := s.(*AggregateStage); ok {
			agg = a
		}
	}
	require.NotNil(t, agg)
	assert.Equal(t, "count", agg.Func)
	assert.Equal(t, []string{"event_type"}, agg.GroupBy)
}

func TestParse_ChoiceResults(t *testing.T) {
	q, err := Parse("choice landing_h1 | results signup | window 7d | unit user_id")
	require.NoError(t, err)

	src, ok := q.Source.(*ChoiceSource)
	require.True(t, ok)
	assert.Equal(t, "landing_h1", src.Key)
	require.Len(t, q.Stages, 3)
	results, ok := q.Stages[0].(*ResultsStage)
	require.True(t, ok)
	assert.Equal(t, "signup", results.MetricKey)
	window, ok := q.Stages[1].(*WindowStage)
	require.True(t, ok)
	assert.Equal(t, "7d", window.Duration)
	unit, ok := q.Stages[2].(*UnitStage)
	require.True(t, ok)
	assert.Equal(t, "user_id", unit.Unit)
}

func TestParse_TimeBucketed(t *testing.T) {
	q, err := Parse("signup | last 30d | count by day, _browser")
	require.NoError(t, err)

	var agg *AggregateStage
	for _, s := range q.Stages {
		if a, ok := s.(*AggregateStage); ok {
			agg = a
		}
	}
	require.NotNil(t, agg)
	assert.Equal(t, "count", agg.Func)
	assert.Equal(t, []string{"day", "_browser"}, agg.GroupBy)
}

func TestParse_LatestStage(t *testing.T) {
	q, err := Parse("theme_changed | latest event_properties.theme")
	require.NoError(t, err)

	var latest *LatestStage
	for _, s := range q.Stages {
		if l, ok := s.(*LatestStage); ok {
			latest = l
		}
	}
	require.NotNil(t, latest)
	assert.Equal(t, "event_properties.theme", latest.Field)
	assert.Equal(t, fieldDistinctID, latest.PerField)
}

func TestParse_LatestStageWithPerField(t *testing.T) {
	q, err := Parse("theme_changed | latest event_properties.theme per event_properties.account_id")
	require.NoError(t, err)

	var latest *LatestStage
	for _, s := range q.Stages {
		if l, ok := s.(*LatestStage); ok {
			latest = l
		}
	}
	require.NotNil(t, latest)
	assert.Equal(t, "event_properties.theme", latest.Field)
	assert.Equal(t, "event_properties.account_id", latest.PerField)
}

func TestParse_LatestStageErrors(t *testing.T) {
	_, err := Parse("theme_changed | latest")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected field after 'latest'")

	_, err = Parse("theme_changed | latest event_properties.theme per")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected field after 'per'")
}

func TestParse_WhereClause(t *testing.T) {
	q, err := Parse(`signup | where _platform = "web" and event_properties.plan != "free" | last 7d | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	assert.Len(t, ws.Conditions, 2)
	assert.Equal(t, "_platform", ws.Conditions[0].Field)
	assert.Equal(t, "=", ws.Conditions[0].Operator)
	assert.Equal(t, "web", ws.Conditions[0].Value)
	assert.Equal(t, "event_properties.plan", ws.Conditions[1].Field)
	assert.Equal(t, "!=", ws.Conditions[1].Operator)
	assert.Equal(t, "free", ws.Conditions[1].Value)
	assert.Equal(t, []string{"and"}, ws.Operators)
}

func TestParse_WhereIn(t *testing.T) {
	q, err := Parse(`signup | where event_properties.plan in ("pro", "enterprise") | last 7d | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	assert.Equal(t, "in", ws.Conditions[0].Operator)
	assert.Equal(t, []string{"pro", "enterprise"}, ws.Conditions[0].Values)
}

func TestParse_WhereInBracketList(t *testing.T) {
	q, err := Parse(`signup | where event_properties.plan in ["pro", "enterprise"] | last 7d | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	assert.Equal(t, "in", ws.Conditions[0].Operator)
	assert.Equal(t, []string{"pro", "enterprise"}, ws.Conditions[0].Values)
}

func TestParse_WhereNotInBracketList(t *testing.T) {
	q, err := Parse(`signup | where event_properties.plan not in ["pro", "enterprise"] | last 7d | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	assert.Equal(t, "not in", ws.Conditions[0].Operator)
	assert.Equal(t, []string{"pro", "enterprise"}, ws.Conditions[0].Values)
}

func TestParse_WhereContains(t *testing.T) {
	q, err := Parse(`page_view | where event_properties.url contains "/pricing" | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	assert.Equal(t, "contains", ws.Conditions[0].Operator)
	assert.Equal(t, "/pricing", ws.Conditions[0].Value)
}

func TestParse_WhereExists(t *testing.T) {
	q, err := Parse(`signup | where event_properties.plan exists | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	assert.Equal(t, "exists", ws.Conditions[0].Operator)
}

func TestParse_Funnel(t *testing.T) {
	q, err := Parse("funnel signup -> activate -> purchase | last 30d | window 7d")
	require.NoError(t, err)

	src, ok := q.Source.(*FunnelSource)
	require.True(t, ok)
	assert.Equal(t, []string{"signup", "activate", "purchase"}, src.Steps)

	var ws *WindowStage
	for _, s := range q.Stages {
		if w, ok := s.(*WindowStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	assert.Equal(t, "7d", ws.Duration)
}

func TestParse_FunnelExclude(t *testing.T) {
	q, err := Parse("funnel signup -> purchase exclude support_ticket, refund | window 7d")
	require.NoError(t, err)

	src, ok := q.Source.(*FunnelSource)
	require.True(t, ok)
	assert.Equal(t, []string{"signup", "purchase"}, src.Steps)
	assert.Equal(t, []string{"support_ticket", "refund"}, src.Excludes)
}

func TestParse_FunnelWithBreakdown(t *testing.T) {
	q, err := Parse("funnel signup -> purchase | last 30d | by _platform")
	require.NoError(t, err)

	_, ok := q.Source.(*FunnelSource)
	require.True(t, ok)

	var gb *GroupByStage
	for _, s := range q.Stages {
		if g, ok := s.(*GroupByStage); ok {
			gb = g
		}
	}
	require.NotNil(t, gb)
	assert.Equal(t, []string{"_platform"}, gb.Fields)
}

func TestParse_Retention(t *testing.T) {
	q, err := Parse("retention signup | last 12w | by week")
	require.NoError(t, err)

	src, ok := q.Source.(*RetentionSource)
	require.True(t, ok)
	assert.Equal(t, "signup", src.StartEvent)
	assert.Empty(t, src.ReturnEvent)
}

func TestParse_RetentionReturning(t *testing.T) {
	q, err := Parse("retention signup returning purchase | last 90d | by month")
	require.NoError(t, err)

	src, ok := q.Source.(*RetentionSource)
	require.True(t, ok)
	assert.Equal(t, "signup", src.StartEvent)
	assert.Equal(t, "purchase", src.ReturnEvent)
}

func TestParse_Lifecycle(t *testing.T) {
	q, err := Parse("lifecycle page_view | last 12w | by week")
	require.NoError(t, err)

	src, ok := q.Source.(*LifecycleSource)
	require.True(t, ok)
	assert.Equal(t, "page_view", src.EventType)
}

func TestParse_Stickiness(t *testing.T) {
	q, err := Parse("stickiness page_view | last 30d")
	require.NoError(t, err)

	src, ok := q.Source.(*StickinessSource)
	require.True(t, ok)
	assert.Equal(t, "page_view", src.EventType)
}

func TestParse_PathsFrom(t *testing.T) {
	q, err := Parse("paths from signup | last 30d | depth 8")
	require.NoError(t, err)

	src, ok := q.Source.(*PathSource)
	require.True(t, ok)
	assert.Equal(t, "from", src.Direction)
	assert.Equal(t, "signup", src.EventType)

	var ds *DepthStage
	for _, s := range q.Stages {
		if d, ok := s.(*DepthStage); ok {
			ds = d
		}
	}
	require.NotNil(t, ds)
	assert.Equal(t, 8, ds.N)
}

func TestParse_PathsTo(t *testing.T) {
	q, err := Parse("paths to purchase | last 30d")
	require.NoError(t, err)

	src, ok := q.Source.(*PathSource)
	require.True(t, ok)
	assert.Equal(t, "to", src.Direction)
	assert.Equal(t, "purchase", src.EventType)
}

func TestParse_Sessions(t *testing.T) {
	q, err := Parse("sessions | last 7d | count by day")
	require.NoError(t, err)

	_, ok := q.Source.(*SessionSource)
	require.True(t, ok)
}

func TestParse_User(t *testing.T) {
	q, err := Parse(`user "user-abc-123" | last 30d`)
	require.NoError(t, err)

	src, ok := q.Source.(*UserSource)
	require.True(t, ok)
	assert.Equal(t, "user-abc-123", src.UserID)
}

func TestParse_Users(t *testing.T) {
	q, err := Parse(`users | where email_domain = "example.com" | list`)
	require.NoError(t, err)
	_, ok := q.Source.(*UsersSource)
	require.True(t, ok)
}

func TestParse_Formula(t *testing.T) {
	q, err := Parse("formula count(purchase) / count(signup) | last 30d | by day")
	require.NoError(t, err)

	src, ok := q.Source.(*FormulaSource)
	require.True(t, ok)
	assert.Equal(t, "count", src.Expr.Left.Func)
	assert.Equal(t, "purchase", src.Expr.Left.EventType)
	assert.Equal(t, []string{"/"}, src.Expr.Ops)
	require.Len(t, src.Expr.Right, 1)
	assert.Equal(t, "count", src.Expr.Right[0].Func)
	assert.Equal(t, "signup", src.Expr.Right[0].EventType)
}

func TestParse_UniqueDefault(t *testing.T) {
	q, err := Parse("signup | last 30d | unique by day")
	require.NoError(t, err)

	var agg *AggregateStage
	for _, s := range q.Stages {
		if a, ok := s.(*AggregateStage); ok {
			agg = a
		}
	}
	require.NotNil(t, agg)
	assert.Equal(t, "unique", agg.Func)
	assert.Empty(t, agg.Field)
}

func TestParse_SumWithField(t *testing.T) {
	q, err := Parse("purchase | last 30d | sum event_properties.revenue by week")
	require.NoError(t, err)

	var agg *AggregateStage
	for _, s := range q.Stages {
		if a, ok := s.(*AggregateStage); ok {
			agg = a
		}
	}
	require.NotNil(t, agg)
	assert.Equal(t, "sum", agg.Func)
	assert.Equal(t, "event_properties.revenue", agg.Field)
	assert.Equal(t, []string{"week"}, agg.GroupBy)
}

func TestParse_LimitAndSort(t *testing.T) {
	q, err := Parse("* | last 7d | count by event_type | top 20 | sort count desc")
	require.NoError(t, err)

	var limit *LimitStage
	var sort *SortStage
	for _, s := range q.Stages {
		if l, ok := s.(*LimitStage); ok {
			limit = l
		}
		if ss, ok := s.(*SortStage); ok {
			sort = ss
		}
	}
	require.NotNil(t, limit)
	assert.Equal(t, 20, limit.N)
	require.NotNil(t, sort)
	assert.Equal(t, "count", sort.Field)
	assert.Equal(t, "desc", sort.Direction)
}

func TestParse_TimeRangeFromTo(t *testing.T) {
	q, err := Parse("signup | from 2026-01-01 to 2026-02-01 | count")
	require.NoError(t, err)

	var tr *TimeRangeStage
	for _, s := range q.Stages {
		if t, ok := s.(*TimeRangeStage); ok {
			tr = t
		}
	}
	require.NotNil(t, tr)
	assert.Equal(t, "2026-01-01", tr.From)
	assert.Equal(t, "2026-02-01", tr.To)
}

func TestParse_TimeShortcuts(t *testing.T) {
	for _, tc := range []struct {
		input    string
		shortcut string
	}{
		{"signup | today | count", "today"},
		{"signup | yesterday | count", "yesterday"},
		{"signup | this week | count", "this week"},
		{"signup | this month | count", "this month"},
	} {
		q, err := Parse(tc.input)
		require.NoError(t, err, "input: %s", tc.input)

		var tr *TimeRangeStage
		for _, s := range q.Stages {
			if t, ok := s.(*TimeRangeStage); ok {
				tr = t
			}
		}
		require.NotNil(t, tr, "input: %s", tc.input)
		assert.Equal(t, tc.shortcut, tr.Shortcut, "input: %s", tc.input)
	}
}

func TestParse_WhereGroupingLeft(t *testing.T) {
	q, err := Parse(`* | where (_browser = "Chrome" or _browser = "Firefox") and _platform = "web" | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	require.Len(t, ws.Conditions, 2)
	require.NotNil(t, ws.Conditions[0].Group)
	assert.Equal(t, "_platform", ws.Conditions[1].Field)
	assert.Equal(t, []string{"and"}, ws.Operators)
}

func TestParse_WhereGroupingRight(t *testing.T) {
	q, err := Parse(`* | where _platform = "web" or (_browser = "Chrome" and _browser = "Firefox") | count`)
	require.NoError(t, err)

	var ws *WhereStage
	for _, s := range q.Stages {
		if w, ok := s.(*WhereStage); ok {
			ws = w
		}
	}
	require.NotNil(t, ws)
	require.Len(t, ws.Conditions, 2)
	assert.Equal(t, "_platform", ws.Conditions[0].Field)
	require.NotNil(t, ws.Conditions[1].Group)
	assert.Equal(t, []string{"or"}, ws.Operators)
}

func TestParse_LegacySyntaxRejected(t *testing.T) {
	// Legacy source-as-filter syntax is no longer supported
	_, err := Parse(`event_type = "page_view" | last 7d | count by _browser`)
	assert.Error(t, err)
}

func TestParse_EmptyQuery(t *testing.T) {
	_, err := Parse("")
	assert.Error(t, err)
}

func TestParse_InvalidSyntax(t *testing.T) {
	_, err := Parse("???")
	assert.Error(t, err)
}

func TestParse_FunnelTooFewSteps(t *testing.T) {
	_, err := Parse("funnel signup | last 30d")
	assert.Error(t, err)
}

func TestParse_CaseInsensitive(t *testing.T) {
	q, err := Parse("FUNNEL signup -> purchase | LAST 30d | WINDOW 7d")
	require.NoError(t, err)
	_, ok := q.Source.(*FunnelSource)
	assert.True(t, ok)
}

func TestParse_List(t *testing.T) {
	q, err := Parse("signup | last 7d | list")
	require.NoError(t, err)

	found := false
	for _, s := range q.Stages {
		if _, ok := s.(*ListStage); ok {
			found = true
		}
	}
	assert.True(t, found)
}

func TestParse_PercentileAgg(t *testing.T) {
	q, err := Parse("purchase | last 30d | p95 event_properties.amount")
	require.NoError(t, err)

	var agg *AggregateStage
	for _, s := range q.Stages {
		if a, ok := s.(*AggregateStage); ok {
			agg = a
		}
	}
	require.NotNil(t, agg)
	assert.Equal(t, "p95", agg.Func)
	assert.Equal(t, "event_properties.amount", agg.Field)
}

// --- Compiler tests ---

func TestCompile_BareEventCount(t *testing.T) {
	q, err := Parse("signup | last 7d | count")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "aggregate", c.Mode)
	assert.Contains(t, c.SQL, "count()")
	assert.Contains(t, c.SQL, "event_type = 'signup'")
	assert.Contains(t, c.SQL, "project_id")
}

func TestCompile_SpecialCharEventSource(t *testing.T) {
	q, err := Parse(`checkout:started | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "event_type = 'checkout:started'")
}

func TestCompile_QuotedSpecialCharEventSource(t *testing.T) {
	q, err := Parse(`"landing/cta.click" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "event_type = 'landing/cta.click'")
}

func TestCompile_WildcardCount(t *testing.T) {
	q, err := Parse("* | last 7d | count")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.NotContains(t, c.SQL, "event_type =")
}

func TestCompile_TimeBucketed(t *testing.T) {
	q, err := Parse("signup | last 30d | count by day, _browser")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "toStartOfDay(time)")
	assert.Contains(t, c.SQL, "_browser")
	assert.Contains(t, c.SQL, "GROUP BY")
}

func TestCompile_GroupByPropertyAliases(t *testing.T) {
	q, err := Parse("signup | last 30d | count by event_properties.channel")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "event_properties['channel'] AS channel")
	assert.Contains(t, c.SQL, "GROUP BY event_properties['channel']")
}

func TestCompile_List(t *testing.T) {
	q, err := Parse("error | last 1h | list")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 50, 0)
	require.NoError(t, err)
	assert.Equal(t, "list", c.Mode)
	assert.Contains(t, c.SQL, "ORDER BY events.time DESC")
}

func TestCompile_DefaultTimeRange(t *testing.T) {
	q, err := Parse("signup | count")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "INTERVAL 7 DAY")
}

func TestCompile_Unique(t *testing.T) {
	q, err := Parse("signup | last 30d | unique")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "uniqExact(coalesce(")
	assert.Contains(t, c.SQL, "mapped_user_id")
}

func TestCompile_Sum(t *testing.T) {
	q, err := Parse("purchase | last 30d | sum event_properties.revenue")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "coalesce(sum(")
	assert.Contains(t, c.SQL, "event_properties_num")
}

func TestCompile_Where(t *testing.T) {
	q, err := Parse(`signup | where _platform = "web" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "_platform = 'web'")
}

func TestCompile_WhereGrouping(t *testing.T) {
	q, err := Parse(`signup | where (_browser = "Chrome" or _browser = "Firefox") and _platform = "web" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "((_browser = 'Chrome' OR _browser = 'Firefox') AND _platform = 'web')")
}

func TestCompile_WhereIn(t *testing.T) {
	q, err := Parse(`signup | where _browser in ("Chrome", "Firefox") | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "_browser IN ('Chrome', 'Firefox')")
}

func TestCompile_WhereInBracketList(t *testing.T) {
	q, err := Parse(`signup | where _browser in ["Chrome", "Firefox"] | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "_browser IN ('Chrome', 'Firefox')")
}

func TestCompile_WhereNotInBracketList(t *testing.T) {
	q, err := Parse(`signup | where _browser not in ["Chrome", "Firefox"] | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "_browser NOT IN ('Chrome', 'Firefox')")
}

func TestCompile_WhereNumericComparatorUsesNumericExpression(t *testing.T) {
	q, err := Parse(`purchase | where event_properties.amount > 10 | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "mapContains(event_properties_num, 'amount')")
	assert.Contains(t, c.SQL, "> 10")
}

func TestCompile_WhereNumericComparatorFallsBackToString(t *testing.T) {
	q, err := Parse(`purchase | where event_properties.amount > "high" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "event_properties['amount'] > 'high'")
}

func TestCompile_WhereExistsOnMapUsesMapContains(t *testing.T) {
	q, err := Parse(`purchase | where event_properties.coupon exists | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "mapContains(event_properties, 'coupon')")
}

func TestCompile_WhereNotExistsOnMapUsesMapContains(t *testing.T) {
	q, err := Parse(`purchase | where user_properties.plan not exists | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "NOT mapContains(user_properties, 'plan')")
}

func TestCompile_Funnel(t *testing.T) {
	q, err := Parse("funnel signup -> activate -> purchase | last 30d | window 7d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "funnel", c.Mode)
	assert.Contains(t, c.SQL, "arrayFirst")
	assert.Contains(t, c.SQL, "FROM events FINAL")
	assert.Contains(t, c.SQL, "device_user_map FINAL")
	assert.Contains(t, c.SQL, "event_type IN ('signup', 'activate', 'purchase')")
	assert.Contains(t, c.SQL, "[toUInt8(1), toUInt8(2), toUInt8(3)],")
}

func TestCompile_FunnelExcludeBetweenSteps(t *testing.T) {
	q, err := Parse("funnel signup -> purchase exclude support_ticket | last 30d | window 7d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "arrayExists")
	assert.Contains(t, c.SQL, "event_type = 'support_ticket', toUInt8(3)")
	assert.Contains(t, c.SQL, "x.2 IN (toUInt8(3))")
}

func TestCompile_Retention(t *testing.T) {
	q, err := Parse("retention signup | last 12w | by week")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "retention", c.Mode)
	assert.Contains(t, c.SQL, "cohorts")
	assert.Contains(t, c.SQL, "device_user_map FINAL")
	assert.Contains(t, c.SQL, "event_type = 'signup'")
	assert.Contains(t, c.SQL, "cohort_week")
}

func TestCompile_Paths(t *testing.T) {
	q, err := Parse("paths from signup | last 30d | depth 5")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "path", c.Mode)
	assert.Contains(t, c.SQL, "WITH identity_events")
	assert.Contains(t, c.SQL, "device_user_map FINAL")
	assert.Contains(t, c.SQL, "event_type = 'signup'")
	assert.Contains(t, c.SQL, "arraySlice")
}

func TestCompile_PathsWindowStage(t *testing.T) {
	q, err := Parse("paths from signup | last 30d | window 7d | depth 5")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "INTERVAL 7 DAY")
	assert.NotContains(t, c.SQL, "INTERVAL 1 HOUR")
}

func TestCompile_PathsByField(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		contains []string
	}{
		{
			name:  "by _path uses resolved field",
			query: "paths from page_view | last 30d | by _path",
			contains: []string{
				"_path AS path_node",
				"event_type = 'page_view'",
				"arraySlice",
			},
		},
		{
			name:  "by _hostname",
			query: "paths from page_view | last 30d | by _hostname",
			contains: []string{
				"_hostname AS path_node",
			},
		},
		{
			name:  "by event_properties key",
			query: "paths from page_view | last 30d | by event_properties.screen_name",
			contains: []string{
				"event_properties['screen_name'] AS path_node",
			},
		},
		{
			name:  "by _path with to direction",
			query: "paths to purchase | last 30d | by _path",
			contains: []string{
				"_path AS path_node",
				"event_type = 'purchase'",
			},
		},
		{
			name:  "by _path_clean",
			query: "paths from page_view | last 30d | by _path_clean",
			contains: []string{
				"_path_clean AS path_node",
			},
		},
		{
			name:  "by field alias _country resolves",
			query: "paths from page_view | last 30d | by _country",
			contains: []string{
				"_geo_country AS path_node",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := Parse(tt.query)
			require.NoError(t, err)
			c, err := Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			assert.Equal(t, "path", c.Mode)
			for _, s := range tt.contains {
				assert.Contains(t, c.SQL, s, "SQL should contain %q", s)
			}
		})
	}
}

func TestCompile_PathsByField_DefaultIsEventType(t *testing.T) {
	// Without | by, paths should still use event_type.
	q, err := Parse("paths from signup | last 30d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "events.event_type AS path_node")
}

func TestCompile_Session(t *testing.T) {
	q, err := Parse("sessions | last 7d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "session", c.Mode)
	assert.Contains(t, c.SQL, "sessions_agg")
	assert.Contains(t, c.SQL, "avg_duration")
	assert.Contains(t, c.SQL, "avg_events")
}

func TestCompile_SessionExplicitCountByDayUsesSessionStartTime(t *testing.T) {
	q, err := Parse("sessions | last 30d | count by day")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "toStartOfDay(sess.min_time) AS day")
	assert.NotContains(t, c.SQL, "toStartOfDay(time)")
}

func TestCompile_Lifecycle(t *testing.T) {
	q, err := Parse("lifecycle page_view | last 12w | by week")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "lifecycle", c.Mode)
	assert.Contains(t, c.SQL, "lifecycle_rows")
	assert.Contains(t, c.SQL, "'Dormant'")
	assert.Contains(t, c.SQL, "period_activity")
}

func TestCompile_Stickiness(t *testing.T) {
	q, err := Parse("stickiness page_view | last 30d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "stickiness", c.Mode)
	assert.Contains(t, c.SQL, "active_days")
	assert.Contains(t, c.SQL, "per_user")
}

func TestCompile_User(t *testing.T) {
	q, err := Parse(`user "user-123" | last 30d`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "user", c.Mode)
	assert.Contains(t, c.SQL, "coalesce(nullIf(events.user_id, ''), nullIf(mapped_user_id, ''), nullIf(events.device_id, '')) = 'user-123'")
	assert.Contains(t, c.SQL, "FROM events FINAL")
}

func TestCompile_Users(t *testing.T) {
	q, err := Parse(`users | where email_domain = "example.com" | list`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "users", c.Mode)
	assert.Contains(t, c.SQL, "FROM user_profiles FINAL")
	assert.Contains(t, c.SQL, "email_domain = 'example.com'")
}

func TestCompile_EventUserScalarProfileField(t *testing.T) {
	q, err := Parse(`* | where user.email_domain = "example.com" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "uprof.email_domain = 'example.com'")
}

func TestCompile_EventSessionFieldJoin(t *testing.T) {
	q, err := Parse(`checkout | where session.utm_source = "google" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "sessions_agg")
	assert.Contains(t, c.SQL, "INNER JOIN (")
	assert.Contains(t, c.SQL, "sess.utm_source = 'google'")
}

func TestCompile_EventUserLastSessionFieldJoin(t *testing.T) {
	q, err := Parse(`purchase | where user_last_session.region = "DE" | last 30d | sum event_properties.amount`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "FROM sessions_agg AS sa")
	assert.Contains(t, c.SQL, "argMax(sess.region, tuple(sess.max_time, sess.min_time, sess.session_id))")
	assert.Contains(t, c.SQL, "uls.region = 'DE'")
}

func TestCompile_EventLatestDefaultAggregate(t *testing.T) {
	q, err := Parse(`theme_changed | latest event_properties.theme`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)

	assert.Equal(t, "latest_aggregate", c.Mode)
	assert.Contains(t, c.SQL, "WITH latest_values AS")
	assert.Contains(t, c.SQL, "events._server_time AS candidate_ingested_at")
	assert.Contains(t, c.SQL, "argMax(candidate_value, tuple(candidate_set_at, candidate_ingested_at)) AS last_value")
	assert.Contains(t, c.SQL, "events.time >= now() - INTERVAL 7 DAY")
	assert.Contains(t, c.SQL, "last_value AS last_value")
	assert.Contains(t, c.SQL, "GROUP BY last_value")
	assert.NotContains(t, c.SQL, "tuple(set_at, insert_id)")
}

func TestCompile_EventLatestExplicitTimeOverridesDefault(t *testing.T) {
	q, err := Parse(`theme_changed | last 90d | latest event_properties.theme`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)

	assert.Contains(t, c.SQL, "events.time >= now() - INTERVAL 90 DAY")
	assert.NotContains(t, c.SQL, "INTERVAL 7 DAY")
}

func TestCompile_EventLatestList(t *testing.T) {
	q, err := Parse(`theme_changed | latest event_properties.theme | list`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)

	assert.Equal(t, "latest", c.Mode)
	assert.Contains(t, c.SQL, "SELECT entity, last_value, set_at FROM latest_values")
	assert.Contains(t, c.SQL, "ORDER BY set_at DESC")
}

func TestCompile_EventLatestUsesIdentityAndProfileJoins(t *testing.T) {
	q, err := Parse(`theme_changed | where user.email_domain = "example.com" | latest event_properties.theme`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)

	assert.Contains(t, c.SQL, "device_user_map FINAL")
	assert.Contains(t, c.SQL, "FROM user_profiles FINAL WHERE project_id = {projectID:UUID}")
	assert.Contains(t, c.SQL, ") AS uprof")
	assert.Contains(t, c.SQL, "uprof.email_domain = 'example.com'")
}

func TestCompile_EventLatestRejectsInvalidPerField(t *testing.T) {
	q, err := Parse(`theme_changed | latest event_properties.theme per session.utm_source`)
	require.NoError(t, err)
	_, err = Compile(q, "test-id", 100, 0)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidLatestPerField)
}

func TestCompile_EventLatestUniqueDefaultsToEntity(t *testing.T) {
	for _, raw := range []string{
		`theme_changed | latest event_properties.theme | unique`,
		`theme_changed | latest event_properties.theme | unique distinct_id`,
	} {
		t.Run(raw, func(t *testing.T) {
			q, err := Parse(raw)
			require.NoError(t, err)
			c, err := Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			assert.Contains(t, c.SQL, "uniqExact(entity) AS unique_count")
		})
	}
}

func TestCompile_EventLatestNumericAggregateUsesTypedValue(t *testing.T) {
	q, err := Parse(`purchase | latest event_properties.amount | avg last_value`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)

	assert.Contains(t, c.SQL, "argMax(candidate_value_num, tuple(candidate_set_at, candidate_ingested_at)) AS last_value_num")
	assert.Contains(t, c.SQL, "coalesce(avg(last_value_num), 0) AS average")
}

func TestCompile_FunnelUserFieldJoin(t *testing.T) {
	q, err := Parse(`funnel signup -> purchase | where user.email_domain = "example.com" | last 30d`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "FROM user_profiles FINAL WHERE project_id = {projectID:UUID}")
	assert.Contains(t, c.SQL, ") AS uprof")
	assert.Contains(t, c.SQL, "uprof.email_domain = 'example.com'")
}

func TestCompile_RetentionSessionFieldJoin(t *testing.T) {
	q, err := Parse(`retention signup | where session.utm_source = "google" | last 30d | by week`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "sessions_agg")
	assert.Contains(t, c.SQL, "sess.utm_source = 'google'")
}

func TestCompile_PathUserFieldJoin(t *testing.T) {
	q, err := Parse(`paths from signup | where user.email_domain = "example.com" | last 30d`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "FROM user_profiles FINAL WHERE project_id = {projectID:UUID}")
	assert.Contains(t, c.SQL, ") AS uprof")
	assert.Contains(t, c.SQL, "uprof.email_domain = 'example.com'")
}

func TestCompile_SessionUserFieldJoin(t *testing.T) {
	q, err := Parse(`sessions | where user.email_domain = "example.com" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "FROM user_profiles FINAL WHERE project_id = {projectID:UUID}")
	assert.Contains(t, c.SQL, ") AS uprof")
	assert.Contains(t, c.SQL, "uprof.email_domain = 'example.com'")
}

func TestCompile_SessionUserLastSessionFieldJoin(t *testing.T) {
	q, err := Parse(`sessions | where user_last_session.utm_source = "google" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "uls.utm_source = 'google'")
	assert.Contains(t, c.SQL, "FROM sessions_agg AS sa")
}

func TestCompile_UsersUserScalarAliasField(t *testing.T) {
	q, err := Parse(`users | where user.email_domain = "example.com" | list`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "email_domain = 'example.com'")
}

func TestCompile_EventListUserProfileJoinQualifiesEventColumns(t *testing.T) {
	for _, raw := range []string{
		`* | where user.email = "alice@example.com" | last 30d | list`,
		`api:request | where user.email = "alice@example.com" | last 30d | list`,
	} {
		t.Run(raw, func(t *testing.T) {
			q, err := Parse(raw)
			require.NoError(t, err)
			c, err := Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			assert.Equal(t, "list", c.Mode)
			assert.Contains(t, c.SQL, "FROM user_profiles FINAL WHERE project_id = {projectID:UUID}")
			assert.Contains(t, c.SQL, ") AS uprof")
			assert.Contains(t, c.SQL, "uprof.email = 'alice@example.com'")
			assert.Contains(t, c.SQL, "events.user_id AS user_id")
			assert.Contains(t, c.SQL, "events.device_id AS device_id")
			assert.NotContains(t, c.SQL, "\n\tuser_id,")
		})
	}
}

func TestCompile_Formula(t *testing.T) {
	q, err := Parse("formula count(purchase) / count(signup) | last 30d | by day")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "formula", c.Mode)
	assert.Contains(t, c.SQL, "countIf")
	assert.Contains(t, c.SQL, "value")
}

func TestCompileWithOptions_LowMemoryMapDedup(t *testing.T) {
	qMap, err := Parse("* | last 30d | count by event_properties.version | top 20")
	require.NoError(t, err)

	low, err := CompileWithOptions(qMap, "test-id", 100, 0, CompileOptions{LowMemory: true})
	require.NoError(t, err)
	assert.Contains(t, low.SQL, "WITH _wl_resent AS MATERIALIZED")

	high, err := CompileWithOptions(qMap, "test-id", 100, 0, CompileOptions{LowMemory: false})
	require.NoError(t, err)
	assert.NotContains(t, high.SQL, "_wl_resent")
	assert.Contains(t, high.SQL, "FROM events FINAL")

	qScalar, err := Parse("* | last 30d | count by event_type")
	require.NoError(t, err)
	lowScalar, err := CompileWithOptions(qScalar, "test-id", 100, 0, CompileOptions{LowMemory: true})
	require.NoError(t, err)
	assert.NotContains(t, lowScalar.SQL, "_wl_resent")
	assert.Contains(t, lowScalar.SQL, "FROM events FINAL")
}

func TestCompile_FormulaUniqueUsesIdentityStitching(t *testing.T) {
	q, err := Parse("formula unique(signup) / unique(purchase) | last 30d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "device_user_map FINAL")
	assert.Contains(t, c.SQL, "mapped_user_id")
	assert.Contains(t, c.SQL, "uniqExactIf(coalesce(")
}

func TestCompile_FormulaSupportsWhereStage(t *testing.T) {
	q, err := Parse(`formula sum(purchase, event_properties.amount) / count(signup) | where event_properties.channel = "ads" | last 30d`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "formula", c.Mode)
	assert.Contains(t, c.SQL, "event_properties['channel'] = 'ads'")
	assert.Contains(t, c.SQL, "sumIf")
	assert.Contains(t, c.SQL, "countIf")
}

func TestCompile_BareEventWithGroupBy(t *testing.T) {
	q, err := Parse(`page_view | last 7d | count by _browser`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "aggregate", c.Mode)
	assert.Contains(t, c.SQL, "event_type = 'page_view'")
	assert.Contains(t, c.SQL, "_browser")
}

func TestCompile_ConcreteEventDisablesSkipIndexesUnderFinal(t *testing.T) {
	q, err := Parse(`page_view | where event_properties.path = "/pricing" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.True(t, c.Hints.DisableSkipIndexesUnderFinal)
}

func TestCompile_WildcardEventKeepsSkipIndexesUnderFinal(t *testing.T) {
	q, err := Parse(`* | where event_properties.path = "/pricing" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.False(t, c.Hints.DisableSkipIndexesUnderFinal)
}

func TestCompile_WildcardWithExactEventFilterDisablesSkipIndexesUnderFinal(t *testing.T) {
	q, err := Parse(`* | where event_type = "page_view" and event_properties.path = "/pricing" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.True(t, c.Hints.DisableSkipIndexesUnderFinal)
}

func TestCompile_EventTypeDisjunctionKeepsSkipIndexesUnderFinal(t *testing.T) {
	q, err := Parse(`* | where event_type = "page_view" or event_type = "signup" | last 30d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.False(t, c.Hints.DisableSkipIndexesUnderFinal)
}

func TestCompile_UserWithExactEventFilterDisablesSkipIndexesUnderFinal(t *testing.T) {
	q, err := Parse(`user "person@example.com" | where event_type = "api:request" | last 30d | list`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.True(t, c.Hints.DisableSkipIndexesUnderFinal)
}

func TestCompile_StickinessDisablesSkipIndexesUnderFinal(t *testing.T) {
	q, err := Parse(`stickiness page_view | last 30d`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.True(t, c.Hints.DisableSkipIndexesUnderFinal)
}

func TestCompile_RejectsUnknownField(t *testing.T) {
	q, err := Parse(`signup | where bogus_field = "x" | count`)
	require.NoError(t, err)
	_, err = Compile(q, "test-id", 100, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field")
}

func TestCompile_UnknownFieldSuggestion(t *testing.T) {
	tests := []struct {
		field string
		hint  string
	}{
		{"_current_url", "_url"},
		{"country", "_country"},
		{"_host", "_hostname"},
		{"_domain", "_hostname"},
		{"_page_title", "_title"},
		{"referrer", "_referrer"},
		{"_referrer_url", "_referrer"},
	}
	for _, tc := range tests {
		t.Run(tc.field, func(t *testing.T) {
			q, err := Parse(fmt.Sprintf(`page_view | where %s = "x" | count`, tc.field))
			require.NoError(t, err)
			_, err = Compile(q, "test-id", 100, 0)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unknown field")
			assert.Contains(t, err.Error(), tc.hint, "error for %s should suggest %s", tc.field, tc.hint)
		})
	}
}

func TestCompile_PromotedSystemFields(t *testing.T) {
	promoted := []string{"_url", "_path", "_hostname", "_title", "_referrer", "_referrer_domain"}
	for _, f := range promoted {
		t.Run(f, func(t *testing.T) {
			q, err := Parse(fmt.Sprintf(`page_view | last 7d | count by %s`, f))
			require.NoError(t, err)
			c, err := Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			assert.Contains(t, c.SQL, f, "promoted field %s should appear in SQL", f)
		})
	}
}

func TestCompile_PageAlias(t *testing.T) {
	q, err := Parse(`page_view | last 7d | count by _page`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "_path", "_page alias should resolve to _path")
}

func TestCompile_SessionPathFields(t *testing.T) {
	fields := []string{"session.landing_path", "session.exit_path", "session.landing_hostname"}
	for _, f := range fields {
		t.Run(f, func(t *testing.T) {
			q, err := Parse(fmt.Sprintf(`sessions | last 7d | count by %s | top 20`, f))
			require.NoError(t, err)
			c, err := Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			// Extract expected alias from field name (e.g. "session.landing_path" -> "landing_path")
			parts := f[len("session."):]
			assert.Contains(t, c.SQL, parts, "session field %s should appear in SQL", f)
		})
	}
}

func TestParse_FieldsSource(t *testing.T) {
	q, err := Parse("fields | last 7d")
	require.NoError(t, err)
	_, ok := q.Source.(*FieldsSource)
	assert.True(t, ok, "source should be FieldsSource")
}

func TestCompile_FieldsSource(t *testing.T) {
	q, err := Parse("fields | last 7d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "fields", c.Mode)
	assert.Contains(t, c.SQL, "event_type")
	assert.Contains(t, c.SQL, "_browser")
	assert.Contains(t, c.SQL, "_path")
	assert.Contains(t, c.SQL, "_country")
	assert.Contains(t, c.SQL, "event_properties")
	assert.Contains(t, c.SQL, "user_properties")
	assert.Contains(t, c.SQL, "session.landing_path")
}

func TestCompile_FieldsSourceDefaultTimeRange(t *testing.T) {
	q, err := Parse("fields")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "fields", c.Mode)
	assert.Contains(t, c.SQL, "INTERVAL 7 DAY")
}

func TestParse_InspectSourceAll(t *testing.T) {
	q, err := Parse("inspect | last 7d")
	require.NoError(t, err)
	src, ok := q.Source.(*InspectSource)
	assert.True(t, ok, "source should be InspectSource")
	assert.Empty(t, src.EventType, "inspect without event type should be empty (all events)")
}

func TestParse_InspectSourceWildcard(t *testing.T) {
	q, err := Parse("inspect * | last 7d")
	require.NoError(t, err)
	src, ok := q.Source.(*InspectSource)
	assert.True(t, ok, "source should be InspectSource")
	assert.Empty(t, src.EventType, "inspect * should resolve to empty (all events)")
}

func TestParse_InspectSourceEvent(t *testing.T) {
	q, err := Parse("inspect signup | last 30d")
	require.NoError(t, err)
	src, ok := q.Source.(*InspectSource)
	assert.True(t, ok, "source should be InspectSource")
	assert.Equal(t, "signup", src.EventType)
}

func TestParse_InspectSourceQuotedEvent(t *testing.T) {
	q, err := Parse(`inspect "checkout:started" | last 7d`)
	require.NoError(t, err)
	src, ok := q.Source.(*InspectSource)
	assert.True(t, ok, "source should be InspectSource")
	assert.Equal(t, "checkout:started", src.EventType)
}

func TestCompile_InspectAll(t *testing.T) {
	q, err := Parse("inspect * | last 7d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "inspect", c.Mode)
	assert.Contains(t, c.SQL, "event_type")
	assert.Contains(t, c.SQL, "unique_users")
	assert.Contains(t, c.SQL, "first_seen")
	assert.Contains(t, c.SQL, "top_event_properties")
}

func TestCompile_InspectEvent(t *testing.T) {
	q, err := Parse("inspect signup | last 30d")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "inspect", c.Mode)
	assert.Contains(t, c.SQL, "signup")
	assert.Contains(t, c.SQL, "coverage")
	assert.Contains(t, c.SQL, "top_values")
	assert.Contains(t, c.SQL, "inferred_type")
}

func TestCompile_InspectDefaultTimeRange(t *testing.T) {
	q, err := Parse("inspect")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "inspect", c.Mode)
	assert.Contains(t, c.SQL, "INTERVAL 7 DAY")
}

func TestCompile_FieldAliases(t *testing.T) {
	aliases := map[string]string{
		"_country":     "_geo_country",
		"_city":        "_geo_city",
		"_region":      "_geo_region",
		"_region_code": "_geo_region_code",
		"_continent":   "_geo_continent",
		"_timezone":    "_geo_timezone",
		"_latitude":    "_geo_latitude",
		"_longitude":   "_geo_longitude",
		"_postal_code": "_geo_postal_code",
		"_metro_code":  "_geo_metro_code",
		"_page":        "_path",
	}
	for alias, canonical := range aliases {
		t.Run(alias, func(t *testing.T) {
			q, err := Parse(fmt.Sprintf(`page_view | last 7d | count by %s`, alias))
			require.NoError(t, err)
			c, err := Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			assert.Contains(t, c.SQL, canonical, "alias %s should resolve to %s", alias, canonical)
		})
	}
}

func TestCompile_FieldAliasInWhere(t *testing.T) {
	q, err := Parse(`page_view | where _country = "US" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "_geo_country")
}

func TestCompile_RejectsInvalidSortField(t *testing.T) {
	q, err := Parse(`signup | count by event_type | sort bogus_field desc`)
	require.NoError(t, err)
	_, err = Compile(q, "test-id", 100, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid sort field")
}

func TestCompile_MaxLimit(t *testing.T) {
	q, err := Parse("signup | count")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 99999, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "LIMIT 10000")
}

// --- Compiler tests: operators ---

func TestCompile_WhereGreaterOrEqual(t *testing.T) {
	q, err := Parse(`purchase | where event_properties.amount >= 100 | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, ">= 100")
	assert.Contains(t, c.SQL, "mapContains(event_properties_num, 'amount')")
}

func TestCompile_WhereLessOrEqual(t *testing.T) {
	q, err := Parse(`purchase | where event_properties.amount <= 50 | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "<= 50")
	assert.Contains(t, c.SQL, "mapContains(event_properties_num, 'amount')")
}

func TestCompile_WhereRegexMatch(t *testing.T) {
	q, err := Parse(`* | where event_properties.page ~ "^/home" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "match(event_properties['page'], '^/home')")
}

func TestCompile_WhereRegexNotMatch(t *testing.T) {
	q, err := Parse(`* | where event_properties.page !~ "^/admin" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "NOT match(event_properties['page'], '^/admin')")
}

func TestCompile_WhereNotIn(t *testing.T) {
	q, err := Parse(`* | where _browser not in ("Chrome", "Firefox") | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "_browser NOT IN ('Chrome', 'Firefox')")
}

func TestCompile_WhereContains(t *testing.T) {
	q, err := Parse(`* | where event_properties.page contains "/pricing" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "position(event_properties['page'], '/pricing') > 0")
}

func TestCompile_WhereNotContains(t *testing.T) {
	q, err := Parse(`* | where event_properties.page not contains "/admin" | last 7d | count`)
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, c.SQL, "position(event_properties['page'], '/admin') = 0")
}

// --- Compiler tests: percentile aggregations ---

func TestCompile_P90(t *testing.T) {
	q, err := Parse("* | last 30d | p90 event_properties.amount")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "aggregate", c.Mode)
	assert.Contains(t, c.SQL, "quantile(0.90)")
	assert.Contains(t, c.SQL, "event_properties_num")
}

func TestCompile_P95(t *testing.T) {
	q, err := Parse("* | last 30d | p95 event_properties.amount")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "aggregate", c.Mode)
	assert.Contains(t, c.SQL, "quantile(0.95)")
	assert.Contains(t, c.SQL, "event_properties_num")
}

func TestCompile_P99(t *testing.T) {
	q, err := Parse("* | last 30d | p99 event_properties.amount")
	require.NoError(t, err)
	c, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Equal(t, "aggregate", c.Mode)
	assert.Contains(t, c.SQL, "quantile(0.99)")
	assert.Contains(t, c.SQL, "event_properties_num")
}

func TestCompile_LimitIsClampedForAllRecordSources(t *testing.T) {
	t.Parallel()

	for _, input := range []string{
		"signup | list | limit 999999",
		"paths from signup | limit 999999",
		"sessions | limit 999999",
		`user "user-123" | limit 999999`,
		"users | list | limit 999999",
		"formula count(signup) | limit 999999",
		"choice landing_h1 | list | limit 999999",
	} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			q, err := Parse(input)
			require.NoError(t, err)
			compiled, err := Compile(q, "test-id", 100, 0)
			require.NoError(t, err)
			assert.Contains(t, compiled.SQL, "LIMIT 10000")
			assert.NotContains(t, compiled.SQL, "LIMIT 999999")
		})
	}
}

func TestCompile_ChoiceWhereCannotEscapeProjectScope(t *testing.T) {
	t.Parallel()

	q, err := Parse("choice landing_h1 | where user_id exists or user_id not exists | list")
	require.NoError(t, err)
	compiled, err := Compile(q, "test-id", 100, 0)
	require.NoError(t, err)
	assert.Contains(t, compiled.SQL, "AND (user_id != '' OR user_id = '')")
	assert.NotContains(t, compiled.SQL, "AND user_id != '' OR user_id = ''")
}

// --- Field resolution tests ---

func TestResolveField_Core(t *testing.T) {
	for _, f := range []string{"event_type", "user_id", "device_id", "session_id", "time"} {
		col, err := resolveField(f)
		require.NoError(t, err)
		assert.Equal(t, f, col)
	}
}

func TestResolveField_System(t *testing.T) {
	for _, f := range []string{
		"_ip", "_browser", "_os", "_device_type", "_platform",
		"_ingest_origin", "_geo_source", "_geo_country", "_geo_region",
		"_geo_region_code", "_geo_city", "_geo_continent", "_geo_timezone",
		"_geo_metro_code", "_geo_postal_code", "_geo_latitude", "_geo_longitude",
	} {
		col, err := resolveField(f)
		require.NoError(t, err)
		assert.Equal(t, f, col)
	}
}

func TestResolveField_EventProperties(t *testing.T) {
	col, err := resolveField("event_properties.plan")
	require.NoError(t, err)
	assert.Equal(t, "event_properties['plan']", col)
}

func TestResolveField_UserProperties(t *testing.T) {
	col, err := resolveField("user_properties.company")
	require.NoError(t, err)
	assert.Equal(t, "user_properties['company']", col)
}

func TestResolveField_Unknown(t *testing.T) {
	_, err := resolveField("bogus_field")
	assert.Error(t, err)
}
