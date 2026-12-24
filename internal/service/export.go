package service

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// UserData is one kind of what is stored about a user.
type UserData struct {
	// Record names the kind: profile, device or event.
	Record string
	query  string
	args   []any
}

// UserData returns everything stored about a user, to be read one after another.
// Sessions and choice exposures are computed from the events.
func (s *ErasureService) UserData(ctx context.Context, projectID, userID string) ([]UserData, error) {
	if userID == "" {
		return nil, ErrNoUserID
	}
	err := s.flush(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := findUserRows(ctx, s.ch, projectID, userID, time.Time{})
	if err != nil {
		return nil, err
	}
	// The order is the table's own, so ClickHouse reads and sends a little at a time
	// and never has to hold and sort all of it. All columns, so that none is forgotten.
	table := func(name, where string) string {
		return fmt.Sprintf("SELECT * FROM %s FINAL WHERE %s", name, where) //nolint:unqueryvet // see above
	}
	return []UserData{
		{"profile", table(tableProfiles, rows.profile), rows.args},
		{"device", table(tableLinks, rows.links), rows.args},
		{"event", table(tableByUser, rows.named) + " ORDER BY time", rows.args},
		{"event", table(tableByUser, rows.unnamed) + " ORDER BY time", rows.args},
	}, nil
}

// Query reads the rows in small blocks. The driver holds three of them for as long
// as the reader takes.
func (d *UserData) Query(ctx context.Context, s *ErasureService) (driver.Rows, error) {
	rows, err := s.ch.Query(clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"max_block_size": 500, "max_threads": 1, "max_final_threads": 1,
	})), d.query, d.args...)
	if err != nil {
		return nil, fmt.Errorf("read %s rows: %w", d.Record, err)
	}
	return rows, nil
}
