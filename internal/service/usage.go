package service

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// UsageDay is one project's activity on one UTC day.
type UsageDay struct {
	Date           string `json:"date"`
	EventsIngested int64  `json:"events_ingested"`
	// EventsStored has always been zero; released CLIs read it.
	EventsStored int64 `json:"events_stored"`
	QueriesRun   int64 `json:"queries_run"`
}

// UsageService counts events and queries per project and day.
type UsageService struct {
	db *sql.DB
}

// NewUsageService creates a usage service.
func NewUsageService(sqlDB *sql.DB) *UsageService {
	return &UsageService{db: sqlDB}
}

// AddEvents counts a flushed batch of events toward today.
func (s *UsageService) AddEvents(ctx context.Context, events []EnrichedEvent) error {
	counts := make(map[string]int64)
	for i := range events {
		counts[events[i].ProjectID]++
	}
	for projectID, n := range counts {
		err := s.add(ctx, projectID, n, 0)
		if err != nil {
			return err
		}
	}
	return nil
}

// AddQuery counts one query toward today.
func (s *UsageService) AddQuery(ctx context.Context, projectID string) error {
	return s.add(ctx, projectID, 0, 1)
}

// List returns a project's usage between two inclusive YYYY-MM-DD dates.
func (s *UsageService) List(ctx context.Context, projectID, from, to string) ([]UsageDay, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT date, events_ingested, queries_run FROM usage_daily
		WHERE project_id = $1 AND date >= $2 AND date <= $3
		ORDER BY date
	`, projectID, from, to)
	if err != nil {
		return nil, fmt.Errorf("list usage: %w", err)
	}
	defer rows.Close()

	days := []UsageDay{}
	for rows.Next() {
		var d UsageDay
		scanErr := rows.Scan(&d.Date, &d.EventsIngested, &d.QueriesRun)
		if scanErr != nil {
			return nil, fmt.Errorf("scan usage: %w", scanErr)
		}
		days = append(days, d)
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return nil, fmt.Errorf("iterate usage: %w", rowsErr)
	}
	return days, nil
}

func (s *UsageService) add(ctx context.Context, projectID string, events, queries int64) error {
	// The project may have been deleted since the event or query was accepted.
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO usage_daily (project_id, date, events_ingested, queries_run)
		SELECT id, $2, $3, $4 FROM projects WHERE id = $1
		ON CONFLICT (project_id, date) DO UPDATE SET
			events_ingested = usage_daily.events_ingested + excluded.events_ingested,
			queries_run = usage_daily.queries_run + excluded.queries_run
	`, projectID, time.Now().UTC().Format(time.DateOnly), events, queries)
	if err != nil {
		return fmt.Errorf("count usage for project %s: %w", projectID, err)
	}
	return nil
}
