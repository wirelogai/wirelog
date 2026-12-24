//nolint:goconst // AST mode strings are public query result mode identifiers.
package query

// Shared granularity keywords used across parsing/validation/compilation.
const (
	granularityHour    = "hour"
	granularityDay     = "day"
	granularityWeek    = "week"
	granularityMonth   = "month"
	granularityQuarter = "quarter"
	granularityYear    = "year"
)

// Query is the top-level AST node. Source determines the query type;
// Stages are pipe-separated modifiers (where, time range, aggregation, etc.).
type Query struct {
	Source Source
	Stages []Stage
}

// Mode returns the query type string for output formatting.
func (q *Query) Mode() string {
	switch q.Source.(type) {
	case *EventSource:
		return "event"
	case *FunnelSource:
		return "funnel"
	case *RetentionSource:
		return "retention"
	case *PathSource:
		return "path"
	case *SessionSource:
		return "session"
	case *LifecycleSource:
		return "lifecycle"
	case *StickinessSource:
		return "stickiness"
	case *UserSource:
		return "user"
	case *UsersSource:
		return "users"
	case *FormulaSource:
		return "formula"
	case *FieldsSource:
		return "fields"
	case *InspectSource:
		return "inspect"
	case *ChoiceSource:
		return "choice"
	default:
		return "event"
	}
}

// --- Sources ---

// Source is the interface implemented by all query source types (event, funnel, retention, etc.).
type Source interface{ sourceNode() }

// EventSource represents a single-event source: "signup" or "*" (all events).
type EventSource struct {
	EventType string // empty string means "*" (all events)
}

func (*EventSource) sourceNode() {}

// FunnelSource represents a multi-step funnel source: "funnel signup -> activate -> purchase".
type FunnelSource struct {
	Steps    []string // at least 2 event types
	Excludes []string // optional excluded events between steps
}

func (*FunnelSource) sourceNode() {}

// RetentionSource represents a cohort retention source: "retention signup [returning purchase]".
type RetentionSource struct {
	StartEvent  string
	ReturnEvent string // empty means "any event"
}

func (*RetentionSource) sourceNode() {}

// PathSource represents a user-path analysis source: "paths from signup" or "paths to purchase".
type PathSource struct {
	Direction string // "from" or "to"
	EventType string
}

func (*PathSource) sourceNode() {}

// SessionSource represents a session-level analysis source: "sessions".
type SessionSource struct{}

func (*SessionSource) sourceNode() {}

// LifecycleSource represents lifecycle analysis for one event type: "lifecycle page_view".
type LifecycleSource struct {
	EventType string
}

func (*LifecycleSource) sourceNode() {}

// StickinessSource represents stickiness analysis for one event type: "stickiness page_view".
type StickinessSource struct {
	EventType string
}

func (*StickinessSource) sourceNode() {}

// UserSource represents a single-user timeline source: "user \"user-abc-123\"".
type UserSource struct {
	UserID string
}

func (*UserSource) sourceNode() {}

// UsersSource represents a user-directory source: "users".
type UsersSource struct{}

func (*UsersSource) sourceNode() {}

// FieldsSource represents a field introspection source: "fields".
// Returns the list of queryable system/core fields plus dynamic property keys
// present in recent data.
type FieldsSource struct{}

func (*FieldsSource) sourceNode() {}

// InspectSource represents an event-type inspection source: "inspect signup" or "inspect *".
// Returns event types with their counts, property keys, top values, and coverage.
type InspectSource struct {
	EventType string // empty string means "*" (all events → summary)
}

func (*InspectSource) sourceNode() {}

// ChoiceSource represents a client-side choice result source.
type ChoiceSource struct {
	Key string
}

func (*ChoiceSource) sourceNode() {}

// FormulaSource represents a computed formula source: "formula count(signup) / unique(purchase)".
type FormulaSource struct {
	Expr *FormulaExpr
}

func (*FormulaSource) sourceNode() {}

// FormulaExpr represents a mathematical expression combining multiple metric references.
type FormulaExpr struct {
	Left  *MetricRef
	Ops   []string // "/", "*", "+", "-"
	Right []*MetricRef
}

// MetricRef represents a single metric reference in a formula, e.g. count(signup) or sum(purchase, revenue).
type MetricRef struct {
	Func      string // "count", "unique", "sum", "avg"
	EventType string // required
	Field     string // optional, for sum/avg/unique
}

// --- Stages ---

// Stage is the interface implemented by all pipe stage types (where, time range, aggregate, etc.).
type Stage interface{ stageNode() }

// WhereStage represents a filter clause: "where _platform = \"web\" and event_properties.plan != \"free\"".
type WhereStage struct {
	Conditions []WhereCondition
	Operators  []string // "and" or "or", len = len(Conditions) - 1
}

func (*WhereStage) stageNode() {}

// WhereCondition represents a single filter condition in a where clause.
//
//nolint:govet // fieldalignment: keep AST field order readable for parser/compiler consumers.
type WhereCondition struct {
	Group    *WhereStage
	Values   []string // for "in"/"not in"
	Field    string   // e.g. "_platform", "event_properties.plan"
	Operator string   // "=", "!=", ">", "<", ">=", "<=", "~", "!~", "in", "not in", "contains", "not contains", "exists", "not exists"
	Value    string   // for most operators; empty for "exists"/"not exists"
}

// TimeRangeStage represents a time range filter: "last 7d", "from 2026-01-01 to 2026-02-01", or shortcuts like "today".
type TimeRangeStage struct {
	Last     string // e.g. "7d", "24h"
	From     string // e.g. "2026-01-01"
	To       string // e.g. "2026-02-01"
	Shortcut string // "today", "yesterday", "this week", "this month", "this quarter", "this year"
}

func (*TimeRangeStage) stageNode() {}

// AggregateStage represents an aggregation: "count by day, _browser" or "sum event_properties.revenue by week".
type AggregateStage struct {
	Func    string   // "count", "unique", "sum", "avg", "min", "max", "median", "p90", "p95", "p99"
	Field   string   // optional target field (default depends on func)
	GroupBy []string // mix of granularities ("day","week","month","hour","quarter") and fields
}

func (*AggregateStage) stageNode() {}

// LatestStage represents a latest-value projection: "latest event_properties.theme [per distinct_id]".
type LatestStage struct {
	Field    string // value field, e.g. event_properties.theme
	PerField string // entity field, default distinct_id
}

func (*LatestStage) stageNode() {}

// ListStage represents a raw event listing stage: "list".
type ListStage struct{}

func (*ListStage) stageNode() {}

// WindowStage represents a funnel completion window: "window 7d".
type WindowStage struct {
	Duration string
}

func (*WindowStage) stageNode() {}

// UnitStage selects the identity unit used by a result packet.
type UnitStage struct {
	Unit string
}

func (*UnitStage) stageNode() {}

// DepthStage represents a path depth limit: "depth 5" (paths-only: max steps).
type DepthStage struct {
	N int
}

func (*DepthStage) stageNode() {}

// SortStage represents result ordering: "sort count desc".
type SortStage struct {
	Field     string
	Direction string // "asc" or "desc"
}

func (*SortStage) stageNode() {}

// LimitStage represents a result limit: "top 20" or "limit 100".
type LimitStage struct {
	N int
}

func (*LimitStage) stageNode() {}

// GroupByStage represents a standalone group-by clause: "by week" or "by _platform" (for funnels/retention).
type GroupByStage struct {
	Fields []string
}

func (*GroupByStage) stageNode() {}

// ResultsStage requests a choice result packet.
type ResultsStage struct {
	MetricKey string
}

func (*ResultsStage) stageNode() {}

// --- Helpers ---

// IsGranularity returns true if the token is a time granularity keyword.
func IsGranularity(s string) bool {
	switch s {
	case granularityHour, granularityDay, granularityWeek, granularityMonth, granularityQuarter:
		return true
	}
	return false
}
