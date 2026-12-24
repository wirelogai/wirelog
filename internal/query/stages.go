package query

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// ErrStageNotUsed means that the query has a stage which its source would ignore.
var ErrStageNotUsed = errors.New("stage not supported here")

func stageName(stage Stage) string {
	switch stage.(type) {
	case *WhereStage:
		return "where"
	case *TimeRangeStage:
		return "a time range"
	case *AggregateStage:
		return "an aggregation, such as count"
	case *LatestStage:
		return "latest"
	case *ListStage:
		return "list"
	case *WindowStage:
		return "window"
	case *UnitStage:
		return "unit"
	case *DepthStage:
		return "depth"
	case *SortStage:
		return "sort"
	case *LimitStage:
		return "limit"
	case *GroupByStage:
		return "by"
	case *ResultsStage:
		return "results"
	}
	return fmt.Sprintf("%T", stage)
}

// usedStages returns an example of each stage that the source's compiler reads.
func usedStages(q *Query) []Stage {
	where, period, count, by := &WhereStage{}, &TimeRangeStage{}, &AggregateStage{}, &GroupByStage{}
	list, sort, limit := &ListStage{}, &SortStage{}, &LimitStage{}
	switch q.Source.(type) {
	case *EventSource:
		return []Stage{where, period, count, &LatestStage{}, list, sort, limit}
	case *FunnelSource:
		return []Stage{where, period, &WindowStage{}, by, limit}
	case *RetentionSource:
		return []Stage{where, period, by, limit}
	case *PathSource:
		return []Stage{where, period, &WindowStage{}, &DepthStage{}, by, limit}
	case *SessionSource:
		return []Stage{where, period, count, sort, limit}
	case *LifecycleSource:
		return []Stage{where, period, by, limit}
	case *StickinessSource:
		return []Stage{where, period, limit}
	case *UserSource:
		return []Stage{where, period, count, list, sort, limit}
	case *UsersSource:
		return []Stage{where, period, count, list, sort, limit}
	case *FieldsSource:
		return []Stage{period, limit}
	case *InspectSource:
		return []Stage{period, limit}
	case *FormulaSource:
		return []Stage{where, period, by, limit}
	case *ChoiceSource:
		results := &ResultsStage{}
		if slices.ContainsFunc(q.Stages, func(s Stage) bool { return stageName(s) == stageName(results) }) {
			return []Stage{results, &UnitStage{}, &WindowStage{}}
		}
		return []Stage{where, period, count, list, by, limit}
	}
	return nil
}

// checkStages refuses a stage that the source would ignore, and a second one of
// a kind of which only the last counts. An answer without a filter looks just
// like one with it, so whoever asked would not notice.
func checkStages(q *Query) error {
	used := usedStages(q)
	seen := map[reflect.Type]bool{}
	for _, stage := range q.Stages {
		name, kind := stageName(stage), reflect.TypeOf(stage)
		if !slices.ContainsFunc(used, func(u Stage) bool { return reflect.TypeOf(u) == kind }) {
			names := make([]string, len(used))
			for i, u := range used {
				names[i] = stageName(u)
			}
			source := strings.ToLower(strings.TrimSuffix(reflect.TypeOf(q.Source).Elem().Name(), "Source"))
			return fmt.Errorf("%w: a query on %s doesn't use %s, only %s", ErrStageNotUsed, source, name, strings.Join(names, ", "))
		}
		if _, where := stage.(*WhereStage); seen[kind] && !where {
			return fmt.Errorf("%w: %s can be there only once", ErrStageNotUsed, name)
		}
		seen[kind] = true
	}
	return checkCombination(q)
}

// checkCombination refuses stages that a source knows, but would ignore as they
// are used here.
func checkCombination(q *Query) error {
	st := extractStages(q)
	refuse := func(reason string) error { return fmt.Errorf("%w: %s", ErrStageNotUsed, reason) }
	if st.list && (st.agg != nil || st.groupBy != nil) {
		return refuse("list gives the rows themselves, so it can't be combined with an aggregation or by. Remove one of them")
	}
	var periods, fields []string
	if st.groupBy != nil {
		for _, field := range st.groupBy.Fields {
			if IsGranularity(field) {
				periods = append(periods, field)
			} else {
				fields = append(fields, field)
			}
		}
	}
	switch q.Source.(type) {
	case *PathSource:
		if len(periods)+len(fields) > 1 {
			return refuse("paths can be drawn by one field only")
		}
	case *LifecycleSource, *RetentionSource:
		if len(periods) > 1 || len(periods) == 1 && !slices.Contains([]string{granularityDay, granularityWeek, granularityMonth}, periods[0]) {
			return refuse("choose one of day, week and month")
		}
		if _, lifecycle := q.Source.(*LifecycleSource); lifecycle && len(fields) > 0 {
			return refuse("lifecycle can be grouped by day, week or month only. Use where to look at a part of the users")
		}
	case *ChoiceSource:
		if st.agg != nil && st.agg.Func != funcCount {
			return refuse("exposures of a choice can only be counted. Use results <event> to measure an outcome")
		}
		if st.agg != nil && len(st.agg.GroupBy) > 0 && st.groupBy != nil {
			return refuse("by can be there only once")
		}
	}
	return nil
}

// formulaByCount reads "formula ... | count by day" as "| by day". The formula says
// what to count, so it can't mean anything else.
func formulaByCount(q *Query) {
	if _, formula := q.Source.(*FormulaSource); !formula {
		return
	}
	for i, stage := range q.Stages {
		agg, ok := stage.(*AggregateStage)
		if ok && agg.Func == funcCount && len(agg.GroupBy) > 0 {
			q.Stages[i] = &GroupByStage{Fields: agg.GroupBy}
		}
	}
}
