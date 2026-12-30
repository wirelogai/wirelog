package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"wirelog/internal/chserver"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	pollFast    = 20 * time.Millisecond
	pollSlow    = 250 * time.Millisecond
	killTimeout = 10 * time.Second
	// purgeTimeout bounds the wait. ClickHouse goes on after it.
	purgeTimeout = time.Hour
	// maxHold bounds how long inserts wait while ClickHouse lists its parts. A
	// backup that needs longer is given up and tried again later.
	maxHold = 10 * time.Second
)

var (
	errHeldTooLong   = errors.New("ClickHouse was slow to list its parts, so writes went on without this backup")
	errEventsBackup  = errors.New("ClickHouse could not write the events backup")
	errEventsRestore = errors.New("ClickHouse could not restore the events backup")
	errRowCounts     = errors.New("restored row counts do not match the manifest")
	errPartUnknown   = errors.New("cannot count the rows of a part in the backup")
	errTooSlow       = errors.New("the bucket took far too long")
	errTableExists   = errors.New("the WireLog database is not empty")
)

// eventStore runs native ClickHouse backups. Bucket credentials are never part
// of the SQL: it names the collection from the server's config file.
type eventStore struct {
	conn    driver.Conn
	maxHold time.Duration
}

func eventsTarget(id string) string {
	return "S3(" + chserver.BucketCollection + ", '" + backupsKey + id + "/" + eventsDir + "')"
}

func (e *eventStore) version(ctx context.Context) (string, error) {
	var v string
	err := e.conn.QueryRow(ctx, "SELECT version()").Scan(&v)
	if err != nil {
		return "", fmt.Errorf("read ClickHouse version: %w", err)
	}
	return v, nil
}

// purge removes the rows of erased users, deleted projects and expired events from
// the files. A deletion only marks them, and a backup copies files, so without
// this a row would stay for as long as ClickHouse has no reason to merge its part.
func (e *eventStore) purge(ctx context.Context) error {
	var tables []string
	err := e.conn.QueryRow(ctx,
		"SELECT groupUniqArray(table) FROM system.parts WHERE database = {db:String} AND active AND has_lightweight_delete",
		driver.NamedValue{Name: "db", Value: chserver.Database}).Scan(&tables)
	if err != nil {
		return fmt.Errorf("look for deleted rows: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, purgeTimeout)
	defer cancel()
	for _, table := range tables {
		err = e.conn.Exec(ctx, "ALTER TABLE "+chserver.Database+"."+quoteName(table)+" APPLY DELETED MASK SETTINGS mutations_sync = 1, max_threads = 1, max_block_size = 8192")
		if err != nil {
			return fmt.Errorf("remove deleted rows from the files of %s: %w", table, err)
		}
	}
	return nil
}

// size is what the WireLog database takes on disk.
func (e *eventStore) size(ctx context.Context) (uint64, error) {
	var n uint64
	err := e.conn.QueryRow(ctx, "SELECT sum(bytes_on_disk) FROM system.parts WHERE database = {db:String}",
		driver.NamedValue{Name: "db", Value: chserver.Database}).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("measure the events: %w", err)
	}
	return n, nil
}

type operation struct {
	status string
	err    string
	files  uint64
	bytes  uint64
}

// backup writes the WireLog database to the bucket and returns how many bytes
// it added. hold stops inserts until ClickHouse has listed the parts to copy,
// so that a table and the ones derived from it are cut at the same moment.
func (e *eventStore) backup(ctx context.Context, id, baseID string, hold func(context.Context) (func(), error), readList func() (io.ReadCloser, error)) (tables map[string]uint64, added uint64, err error) {
	release, err := hold(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("pause writes: %w", err)
	}
	held := time.Now()
	releaseOnce := sync.OnceFunc(func() {
		release()
		log.Printf("Backups: writes waited %s", time.Since(held).Round(time.Millisecond))
	})
	defer releaseOnce()
	ctx, giveUp := context.WithCancelCause(ctx)
	defer giveUp(nil)
	// Tables cut after writes went on would not agree, so this ends the backup.
	tooLong := time.AfterFunc(e.maxHold, func() {
		giveUp(errHeldTooLong)
		releaseOnce()
	})
	defer tooLong.Stop()
	defer func() {
		if err != nil && errors.Is(context.Cause(ctx), errHeldTooLong) {
			err = errHeldTooLong
		}
	}()

	rows := make(map[string]uint64)
	err = e.partRows(ctx, rows)
	if err != nil {
		return nil, 0, err
	}
	sql := "BACKUP DATABASE " + chserver.Database + " TO " + eventsTarget(id)
	if baseID != "" {
		sql += " SETTINGS base_backup = " + eventsTarget(baseID)
	}
	opID, err := e.start(ctx, sql)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errEventsBackup, err)
	}
	op, err := e.wait(ctx, opID, func(op *operation) error {
		// The file count appears once every part is listed and pinned.
		if op.files > 0 && tooLong.Stop() {
			releaseOnce()
			return e.partRows(ctx, rows) // merges went on since the first list
		}
		return nil
	})
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errEventsBackup, err)
	}
	if tooLong.Stop() { // it finished between two looks
		releaseOnce()
		err = e.partRows(ctx, rows)
		if err != nil {
			return nil, 0, err
		}
	}
	list, err := readList()
	if err != nil {
		return nil, 0, err
	}
	defer closeQuietly(list)
	made, err := readFileList(list)
	if err != nil {
		return nil, 0, err
	}
	tables, err = e.emptyTables(ctx)
	if err != nil {
		return nil, 0, err
	}
	for part := range made.parts {
		n, known := rows[part]
		if !known {
			return nil, 0, fmt.Errorf("%w: %s", errPartUnknown, part)
		}
		table, _, _ := strings.Cut(part, "/")
		tables[table] += n
	}
	return tables, op.bytes, nil
}

func (e *eventStore) start(ctx context.Context, sql string) (string, error) {
	var opID, status string
	err := e.conn.QueryRow(ctx, sql+" ASYNC").Scan(&opID, &status)
	if err != nil {
		return "", fmt.Errorf("start: %w", err)
	}
	return opID, nil
}

// wait polls until the operation ends. If ctx ends first it is cancelled.
func (e *eventStore) wait(ctx context.Context, opID string, each func(*operation) error) (*operation, error) {
	interval := pollFast
	for {
		var op operation
		err := e.conn.QueryRow(ctx,
			"SELECT toString(status), error, num_files, uncompressed_size FROM system.backups WHERE id = {id:String}",
			driver.NamedValue{Name: "id", Value: opID},
		).Scan(&op.status, &op.err, &op.files, &op.bytes)
		if err != nil {
			e.cancel(ctx, opID)
			return nil, fmt.Errorf("poll: %w", err)
		}
		if each != nil {
			err = each(&op)
			if err != nil {
				e.cancel(ctx, opID)
				return nil, err
			}
			if op.files > 0 {
				interval = pollSlow
			}
		}
		switch op.status {
		case "BACKUP_CREATED", "RESTORED":
			return &op, nil
		case "CREATING_BACKUP", "RESTORING":
		default:
			return nil, fmt.Errorf("%s: %w", strings.ToLower(op.status), &serverError{firstLine(op.err)})
		}
		sleep(ctx, interval)
	}
}

type serverError struct{ message string }

func (e *serverError) Error() string { return e.message }

// firstLine drops the stack trace ClickHouse appends.
func firstLine(s string) string {
	s, _, _ = strings.Cut(s, ", Stack trace")
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// cancel stops a running backup or restore, so that nothing keeps writing to
// the bucket after we gave up.
func (e *eventStore) cancel(ctx context.Context, opID string) {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
	defer stop()
	err := e.conn.Exec(ctx,
		"KILL QUERY WHERE query_id IN (SELECT query_id FROM system.backups WHERE id = {id:String}) SYNC",
		driver.NamedValue{Name: "id", Value: opID})
	if err != nil {
		log.Printf("Backups: could not cancel the ClickHouse operation: %v", err)
	}
}

// partRows adds the rows of every part on disk, including parts already merged
// away, which ClickHouse keeps for minutes.
func (e *eventStore) partRows(ctx context.Context, into map[string]uint64) error {
	rows, err := e.conn.Query(ctx,
		"SELECT table, name, rows FROM system.parts WHERE database = {db:String}",
		driver.NamedValue{Name: "db", Value: chserver.Database})
	if err != nil {
		return fmt.Errorf("list parts: %w", err)
	}
	defer closeQuietly(rows)
	for rows.Next() {
		var table, name string
		var n uint64
		err = rows.Scan(&table, &name, &n)
		if err != nil {
			return fmt.Errorf("list parts: %w", err)
		}
		into[table+"/"+name] = n
	}
	err = rows.Err()
	if err != nil {
		return fmt.Errorf("list parts: %w", err)
	}
	return nil
}

// emptyTables returns every table that stores rows, each with zero.
func (e *eventStore) emptyTables(ctx context.Context) (map[string]uint64, error) {
	rows, err := e.conn.Query(ctx,
		"SELECT name FROM system.tables WHERE database = {db:String} AND engine LIKE '%MergeTree'",
		driver.NamedValue{Name: "db", Value: chserver.Database})
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	defer closeQuietly(rows)
	tables := make(map[string]uint64)
	for rows.Next() {
		var name string
		err = rows.Scan(&name)
		if err != nil {
			return nil, fmt.Errorf("list tables: %w", err)
		}
		tables[name] = 0
	}
	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	return tables, nil
}

// restore fills an empty database and compares it with the manifest. The tables
// are WireLog's own: whoever can write to the bucket could put any statement
// into the backup's copy of them. Merges are stopped, so the rows can be counted
// as they were backed up, before any merge replaces or combines them.
func (e *eventStore) restore(ctx context.Context, m *Manifest, schema Schema) error {
	existing, err := e.emptyTables(ctx)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return errTableExists
	}
	var filled []string
	err = schema.Create(ctx, e.conn, func(table string) error {
		filled = append(filled, table)
		return e.fill(ctx, m, table)
	})
	if err != nil {
		return fmt.Errorf("create the tables: %w", err)
	}
	created, err := e.emptyTables(ctx)
	if err != nil {
		return err
	}
	tables := slices.Sorted(maps.Keys(created))
	err = e.conn.Exec(ctx, "SYSTEM STOP MERGES")
	if err != nil {
		return fmt.Errorf("stop merges: %w", err)
	}
	err = e.fill(ctx, m, slices.DeleteFunc(slices.Clone(tables), func(name string) bool { return slices.Contains(filled, name) })...)
	if err != nil {
		return err
	}
	err = e.verify(ctx, m.Tables)
	if err != nil {
		return err
	}
	err = e.conn.Exec(ctx, "SYSTEM START MERGES")
	if err != nil {
		return fmt.Errorf("start merges: %w", err)
	}
	return e.reload(ctx, tables)
}

// fill restores the rows of tables that exist and are empty.
func (e *eventStore) fill(ctx context.Context, m *Manifest, tables ...string) error {
	names := make([]string, 0, len(tables))
	for _, table := range tables {
		names = append(names, "TABLE "+chserver.Database+"."+quoteName(table))
	}
	sql := "RESTORE " + strings.Join(names, ", ") + " FROM " + eventsTarget(m.ID) +
		// An older ClickHouse may have written the same table a little differently.
		" SETTINGS create_table = 0, allow_different_table_def = 1"
	if m.BaseID != "" {
		sql += ", base_backup = " + eventsTarget(m.BaseID)
	}
	return e.run(ctx, sql)
}

// reload makes ClickHouse read every table from the disk again. A restored part
// keeps the number of the last deletion that touched it, but the table starts to
// count at the number of its parts, and ClickHouse skips a part whose number is
// not lower than the deletion's. Deletions would do nothing, without an error.
// Loading a table continues after the highest number.
func (e *eventStore) reload(ctx context.Context, tables []string) error {
	for _, table := range tables {
		for _, sql := range []string{"DETACH TABLE " + quoteName(table) + " SYNC", "ATTACH TABLE " + quoteName(table)} {
			err := e.conn.Exec(ctx, sql)
			if err != nil {
				return fmt.Errorf("reload %s: %w", table, err)
			}
		}
	}
	return nil
}

func quoteName(name string) string {
	return "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(name) + "`"
}

func (e *eventStore) run(ctx context.Context, sql string) error {
	opID, err := e.start(ctx, sql)
	if err != nil {
		return fmt.Errorf("%w: %w", errEventsRestore, err)
	}
	_, err = e.wait(ctx, opID, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", errEventsRestore, err)
	}
	return nil
}

func (e *eventStore) verify(ctx context.Context, want map[string]uint64) error {
	got, err := e.emptyTables(ctx)
	if err != nil {
		return err
	}
	rows, err := e.conn.Query(ctx,
		"SELECT table, sum(rows) FROM system.parts WHERE database = {db:String} AND active GROUP BY table",
		driver.NamedValue{Name: "db", Value: chserver.Database})
	if err != nil {
		return fmt.Errorf("count restored rows: %w", err)
	}
	defer closeQuietly(rows)
	for rows.Next() {
		var table string
		var n uint64
		err = rows.Scan(&table, &n)
		if err != nil {
			return fmt.Errorf("count restored rows: %w", err)
		}
		got[table] = n
	}
	err = rows.Err()
	if err != nil {
		return fmt.Errorf("count restored rows: %w", err)
	}
	if !maps.Equal(got, want) {
		return fmt.Errorf("%w: restored %v, expected %v", errRowCounts, got, want)
	}
	return nil
}
