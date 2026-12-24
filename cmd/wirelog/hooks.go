package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/service"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// restoredSchema is the part of a restore that knows WireLog's tables.
type restoredSchema struct{}

func (restoredSchema) Create(ctx context.Context, ch driver.Conn, fill func(table string) error) error {
	return db.CreateRestored(ctx, ch, fill) //nolint:wrapcheck // the caller says what failed
}

func (restoredSchema) Repair(ctx context.Context, sqlitePath string, ch driver.Conn, since time.Time, recorded map[string][]byte) error {
	return withSQLite(ctx, sqlitePath, func(sqlDB *sql.DB) error {
		// Before the upgrade, which would fill gaps with empty tables.
		err := db.CheckComplete(ctx, sqlDB, ch)
		if err != nil {
			return fmt.Errorf("check the restored databases: %w", err)
		}
		err = db.Migrate(ctx, sqlDB, ch)
		if err != nil {
			return fmt.Errorf("upgrade the restored databases: %w", err)
		}
		// SQLite was copied after the events, so a project deleted in between is
		// gone from one and still present in the other.
		err = service.DeleteOrphanedEvents(ctx, sqlDB, ch)
		if err != nil {
			return fmt.Errorf("tidy the restored databases: %w", err)
		}
		err = service.NewInstanceService(sqlDB).EndAllSessions(ctx)
		if err != nil {
			return err //nolint:wrapcheck // the service adds the operation
		}
		return service.ReapplyErasures(ctx, sqlDB, ch, since, recorded)
	})
}

func withSQLite(ctx context.Context, path string, use func(*sql.DB) error) error {
	sqlDB, err := db.OpenSQLite(ctx, path)
	if err != nil {
		return fmt.Errorf("open wirelog.db: %w", err)
	}
	return errors.Join(use(sqlDB), sqlDB.Close())
}
