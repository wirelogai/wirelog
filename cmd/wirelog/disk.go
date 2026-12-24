package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"wirelog/internal/chserver"
	"wirelog/internal/db"
	"wirelog/internal/instance"
)

// checkDisk refuses databases that served before and have been damaged or have lost
// tables or views since. Starting would back up the damage, and fill gaps with
// empty tables.
func checkDisk(ctx context.Context, dir *instance.Dir, dsn string) error {
	ch, err := db.ConnectClickHouse(ctx, dsn)
	if err != nil {
		return fmt.Errorf("check the data directory: %w", err)
	}
	err = withSQLite(ctx, dir.SQLitePath(), func(sqlDB *sql.DB) error {
		damage := db.CheckSQLite(ctx, sqlDB)
		if damage != nil {
			return damage //nolint:wrapcheck // it says which database
		}
		return db.CheckComplete(ctx, sqlDB, ch)
	})
	err = errors.Join(err, ch.Close())
	if err != nil && ctx.Err() == nil {
		return damaged(err)
	}
	return err
}

func damaged(err error) error {
	return fmt.Errorf("%w: the data directory is damaged: %w. To restore from the bucket, start with an empty data directory", errRefused, err)
}

// removeLeftovers deletes the private files of a run that was killed. They hold
// the bucket's secret and ClickHouse's password.
func removeLeftovers(dir *instance.Dir) error {
	return errors.Join(
		chserver.RemoveLeftovers(dir.ClickHousePath()),
	)
}
