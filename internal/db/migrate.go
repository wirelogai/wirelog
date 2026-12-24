// Package db opens and migrates SQLite, which holds projects and settings, and
// ClickHouse, which holds events.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// ErrNewerSchema means the data belongs to a newer version than this one.
var ErrNewerSchema = errors.New("a newer version of WireLog has used this data; run that version or a later one")

//go:embed migrations/*.sql
var sqliteMigrations embed.FS

//go:embed chmigrations/*.sql
var chMigrations embed.FS

// Migrate brings both databases up to date. It is safe to run on every start,
// and on databases restored from an older version's backup.
// It changes nothing if a newer version has already changed either of them.
func Migrate(ctx context.Context, sqlDB *sql.DB, ch driver.Conn) error {
	err := createMigrationTables(ctx, sqlDB, ch)
	if err != nil {
		return err
	}
	err = refuseNewer(ctx, sqlDB, ch)
	if err != nil {
		return err
	}
	err = migrateSQLite(ctx, sqlDB)
	if err != nil {
		return fmt.Errorf("sqlite migrations: %w", err)
	}
	err = runCHMigrations(ctx, ch)
	if err != nil {
		return fmt.Errorf("clickhouse migrations: %w", err)
	}
	return nil
}

// ErrIncomplete means a database that was used before lacks tables or views.
var ErrIncomplete = errors.New("a database lost tables that it had")

var createOrDrop = regexp.MustCompile(`(?m)^(CREATE|DROP) (?:TABLE|VIEW|MATERIALIZED VIEW) (?:IF (?:NOT )?EXISTS )?(\w+)`)

// CheckComplete proves that both databases hold every table and view their
// applied migrations created. Run it on databases that served before and ahead
// of Migrate, which would fill the gaps with empty tables. It changes nothing.
func CheckComplete(ctx context.Context, sqlDB *sql.DB, ch driver.Conn) error {
	var list string
	err := sqlDB.QueryRowContext(ctx, "SELECT coalesce(group_concat(name), '') FROM sqlite_master WHERE type IN ('table', 'view')").Scan(&list)
	if err != nil {
		return fmt.Errorf("list the tables of wirelog.db: %w", err)
	}
	err = checkTables(sqliteMigrations, "migrations/", strings.Split(list, ","), func(applied *string) error {
		return sqlDB.QueryRowContext(ctx, "SELECT coalesce(group_concat(name), '') FROM _migrations").Scan(applied)
	})
	if err != nil {
		return fmt.Errorf("wirelog.db: %w", err)
	}
	var tables []string
	err = ch.QueryRow(ctx, "SELECT groupArray(name) FROM system.tables WHERE database = currentDatabase()").Scan(&tables)
	if err != nil {
		return fmt.Errorf("list the tables of ClickHouse: %w", err)
	}
	err = checkTables(chMigrations, "chmigrations/", tables, func(applied *string) error {
		return ch.QueryRow(ctx, "SELECT arrayStringConcat(groupArray(name), ',') FROM _migrations").Scan(applied)
	})
	if err != nil {
		return fmt.Errorf("ClickHouse: %w", err)
	}
	return nil
}

func checkTables(files fs.FS, dir string, have []string, readApplied func(*string) error) error {
	if !slices.Contains(have, "_migrations") {
		return fmt.Errorf("%w (all of them)", ErrIncomplete)
	}
	var applied string
	err := readApplied(&applied)
	if err != nil {
		return fmt.Errorf("list migrations: %w", err)
	}
	if applied == "" {
		return fmt.Errorf("%w (the list of migrations is empty)", ErrIncomplete)
	}
	expected, err := expectedTables(files, dir, strings.Split(applied, ","))
	if err != nil {
		return err
	}
	for _, name := range expected {
		if !slices.Contains(have, name) {
			return fmt.Errorf("%w (%s)", ErrIncomplete, name)
		}
	}
	return nil
}

// expectedTables returns what the applied migrations left behind, except what a
// later one drops: that one may have been interrupted before it created it
// again, and will be repeated. Migrations of a newer version are not looked at,
// because Migrate refuses them.
func expectedTables(files fs.FS, dir string, applied []string) ([]string, error) {
	paths, err := fs.Glob(files, dir+"*.sql") // sorted by name
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	var expected []string
	for _, path := range paths {
		content, readErr := fs.ReadFile(files, path)
		if readErr != nil {
			return nil, fmt.Errorf("read migration: %w", readErr)
		}
		done := slices.Contains(applied, strings.TrimPrefix(path, dir))
		for _, match := range createOrDrop.FindAllStringSubmatch(string(content), -1) {
			name := match[2]
			expected = slices.DeleteFunc(expected, func(have string) bool { return match[1] == "DROP" && have == name })
			if done && match[1] == "CREATE" && !slices.Contains(expected, name) {
				expected = append(expected, name)
			}
		}
	}
	return expected, nil
}

func createMigrationTables(ctx context.Context, sqlDB *sql.DB, ch driver.Conn) error {
	_, err := sqlDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS _migrations (name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT
	`)
	if err != nil {
		return fmt.Errorf("create sqlite migrations table: %w", err)
	}
	return createCHMigrationTable(ctx, ch)
}

func createCHMigrationTable(ctx context.Context, ch driver.Conn) error {
	err := ch.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS _migrations (
			name String,
			applied_at DateTime DEFAULT now()
		) ENGINE = MergeTree() ORDER BY name
	`)
	if err != nil {
		return fmt.Errorf("create clickhouse migrations table: %w", err)
	}
	return nil
}

// CreateRestored makes the ClickHouse tables as they were in a backup, but from
// WireLog's own migrations. fill restores the rows of one table; the list of
// migrations comes first, and says which others the backup had.
func CreateRestored(ctx context.Context, ch driver.Conn, fill func(table string) error) error {
	err := createCHMigrationTable(ctx, ch)
	if err != nil {
		return err
	}
	err = fill("_migrations")
	if err != nil {
		return err
	}
	var applied []string
	err = ch.QueryRow(ctx, "SELECT arraySort(groupUniqArray(name)) FROM _migrations").Scan(&applied)
	if err != nil {
		return fmt.Errorf("list clickhouse migrations: %w", err)
	}
	if len(applied) == 0 {
		return fmt.Errorf("%w (the list of migrations is empty)", ErrIncomplete)
	}
	for _, name := range applied {
		_, err = fs.Stat(chMigrations, "chmigrations/"+name)
		if err != nil {
			return fmt.Errorf("%w (%q)", ErrNewerSchema, name)
		}
		err = runCHMigration(ctx, ch, name)
		if err != nil {
			return err
		}
	}
	return nil
}

func runCHMigration(ctx context.Context, ch driver.Conn, name string) error {
	content, err := chMigrations.ReadFile("chmigrations/" + name)
	if err != nil {
		return fmt.Errorf("read ch migration %s: %w", name, err)
	}
	// ClickHouse doesn't support multi-statement execution, so split on ';'
	for _, stmt := range splitStatements(string(content)) {
		err = ch.Exec(ctx, stmt)
		if err != nil {
			return fmt.Errorf("execute ch migration %s: %w", name, err)
		}
	}
	return nil
}

// refuseNewer finds migrations that this version does not know.
func refuseNewer(ctx context.Context, sqlDB *sql.DB, ch driver.Conn) error {
	var applied []string
	err := ch.QueryRow(ctx, "SELECT groupArray(name) FROM _migrations").Scan(&applied)
	if err != nil {
		return fmt.Errorf("list clickhouse migrations: %w", err)
	}
	for _, name := range applied {
		_, err = fs.Stat(chMigrations, "chmigrations/"+name)
		if err != nil {
			return fmt.Errorf("%w (%s)", ErrNewerSchema, name)
		}
	}
	rows, err := sqlDB.QueryContext(ctx, "SELECT name FROM _migrations")
	if err != nil {
		return fmt.Errorf("list sqlite migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		err = rows.Scan(&name)
		if err != nil {
			return fmt.Errorf("list sqlite migrations: %w", err)
		}
		_, err = fs.Stat(sqliteMigrations, "migrations/"+name)
		if err != nil {
			return fmt.Errorf("%w (%s)", ErrNewerSchema, name)
		}
	}
	err = rows.Err()
	if err != nil {
		return fmt.Errorf("list sqlite migrations: %w", err)
	}
	return nil
}

func migrateSQLite(ctx context.Context, sqlDB *sql.DB) error {
	entries, err := sqliteMigrations.ReadDir("migrations") // sorted by name
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	for _, entry := range entries {
		err = applySQLiteMigration(ctx, sqlDB, entry.Name())
		if err != nil {
			return fmt.Errorf("%s: %w", entry.Name(), err)
		}
	}
	return nil
}

func applySQLiteMigration(ctx context.Context, sqlDB *sql.DB, name string) error {
	content, err := sqliteMigrations.ReadFile("migrations/" + name)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	// The transaction holds the write lock from the start, so a second process
	// starting at the same time waits here and then sees the migration as done.
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after commit

	var applied int
	err = tx.QueryRowContext(ctx, "SELECT count(*) FROM _migrations WHERE name = $1", name).Scan(&applied)
	if err != nil {
		return fmt.Errorf("check: %w", err)
	}
	if applied > 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, string(content))
	if err != nil {
		return fmt.Errorf("execute: %w", err)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO _migrations (name, applied_at) VALUES ($1, $2)", name, Millis(time.Now()))
	if err != nil {
		return fmt.Errorf("record: %w", err)
	}
	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	log.Printf("Applied SQLite migration: %s", name)
	return nil
}

func runCHMigrations(ctx context.Context, ch driver.Conn) error {
	entries, err := chMigrations.ReadDir("chmigrations")
	if err != nil {
		return fmt.Errorf("read ch migrations dir: %w", err)
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for _, entry := range entries {
		name := entry.Name()

		var count uint64
		checkErr := ch.QueryRow(ctx, "SELECT count() FROM _migrations WHERE name = {name:String}", Param("name", name)).Scan(&count)
		if checkErr != nil {
			return fmt.Errorf("check ch migration %s: %w", name, checkErr)
		}
		if count > 0 {
			continue
		}

		runErr := runCHMigration(ctx, ch, name)
		if runErr != nil {
			return runErr
		}

		recErr := ch.Exec(ctx, "INSERT INTO _migrations (name) VALUES ({name:String})", Param("name", name))
		if recErr != nil {
			return fmt.Errorf("record ch migration %s: %w", name, recErr)
		}

		log.Printf("Applied CH migration: %s", name)
	}

	return nil
}

// splitStatements splits SQL content on ';' boundaries, trimming whitespace
// and filtering out empty statements.
func splitStatements(content string) []string {
	parts := strings.Split(content, ";")
	var result []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}
