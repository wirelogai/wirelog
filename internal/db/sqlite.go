package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

const (
	sqliteMaxConns = 8
	sqliteFileMode = 0o600
)

var errDamaged = errors.New("wirelog.db failed its integrity check")

// OpenSQLite opens the relational database, creating the file when it is missing.
//
// Readers never wait for a writer (WAL). Writers take turns: every transaction
// takes the write lock when it begins, so two that read before writing cannot
// deadlock, and a writer waits up to busy_timeout for its turn. SQL cannot
// change the schema's own table or damage the file, and what a schema can call is
// limited, because the file may come from a bucket.
func OpenSQLite(ctx context.Context, path string) (*sql.DB, error) {
	// Create the file first so that it, and the WAL files that copy its mode, stay private.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, sqliteFileMode) //nolint:gosec // the operator chooses the path
	if err != nil {
		return nil, fmt.Errorf("create sqlite file: %w", err)
	}
	err = file.Close()
	if err != nil {
		return nil, fmt.Errorf("close new sqlite file: %w", err)
	}

	options := url.Values{
		"_txlock":    {"immediate"},
		"_defensive": {"true"},
		"_pragma": {
			"busy_timeout(10000)",
			"journal_mode(WAL)",
			"foreign_keys(ON)",
			"trusted_schema(OFF)",
		},
	}
	dsn := url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: options.Encode()}
	database, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	database.SetMaxOpenConns(sqliteMaxConns)
	database.SetMaxIdleConns(sqliteMaxConns)
	err = database.PingContext(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open sqlite %s: %w", path, err), database.Close())
	}
	return database, nil
}

// CheckSQLite reads the whole database and finds damage that queries may miss.
func CheckSQLite(ctx context.Context, database *sql.DB) error {
	var result string
	err := database.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result)
	if err != nil {
		return fmt.Errorf("check wirelog.db: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("%w: %s", errDamaged, result)
	}
	return nil
}
