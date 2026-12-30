package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/gate"
	"wirelog/internal/policy"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
)

const (
	auditErasure = "erasure"
	auditExport  = "export"

	tableByUser   = "events_by_user"
	tableLinks    = "device_user_map"
	tableProfiles = "user_profiles"

	inProject = "project_id = {projectID:UUID}"

	eventDate    = "_date"
	eventWritten = "_server_time"

	// These keep the query of a deletion short.
	maxErasuresAtOnce = 100
	maxDevicesAtOnce  = 5_000
	// Low-memory settings for erasure lookups and lightweight deletes so they
	// stay well inside a 512 MB server cap alongside queries and merges.
	erasureBlockSize = 8192
)

func erasureCtx(ctx context.Context) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"max_threads":       1,
		"max_final_threads": 1,
		"max_block_size":    erasureBlockSize,
	}))
}

const (
	// Before a deletion, which adds as many replaced parts as its table has, one may
	// await its removal for every replacedPartShare bytes of ClickHouse's memory limit.
	// Each takes about 18 KB, and leaves gaps when it goes. A backup or a long query can
	// hold on to as many as are in use, so replacedPartsSpare more than those are always
	// allowed.
	replacedPartShare  = 256 << 10
	replacedPartsSpare = 1000
	replacedPartsWait  = time.Minute
	replacedPartsPoll  = 200 * time.Millisecond
)

// ErrNoUserID means that a request names no user. Rows without one are not a user's.
var ErrNoUserID = errors.New("a user ID is required")

var errErasureRecord = errors.New("an erasure record in the bucket cannot be read")

// eventTable is a ClickHouse table holding project data, and how old its rows are.
type eventTable struct {
	name string
	// date is the day a row belongs to for retention.
	date string
	// written is when a row was stored; empty when the table does not know.
	written string
	// inUse says which old rows retention must keep; empty for none.
	inUse string
}

// eventTables returns every table that holds project data.
func eventTables() []eventTable {
	const old = inProject + " AND toDate(updated_at) < {cutoff:Date}"
	return []eventTable{
		{name: "events", date: eventDate, written: eventWritten},
		{name: tableByUser, date: eventDate, written: eventWritten},
		{name: "choice_exposures", date: eventDate, written: eventWritten},
		{name: "sessions_agg", date: "toDate(max_time)"},
		// Many events renew neither of these, so their age says nothing about the user's.
		// Links go first: one that stays belongs to a device with events.
		{
			name: tableLinks, date: "toDate(updated_at)", written: "updated_at",
			inUse: "device_id IN (SELECT device_id FROM events WHERE " + inProject + " AND device_id IN (SELECT device_id FROM device_user_map WHERE " + old + "))",
		},
		{
			name: tableProfiles, date: "toDate(updated_at)", written: "updated_at",
			inUse: "user_id IN (SELECT user_id FROM events_by_user WHERE " + inProject + " AND user_id IN (SELECT user_id FROM user_profiles WHERE " + old + ")" +
				" UNION ALL SELECT user_id FROM device_user_map WHERE " + inProject + ")",
		},
	}
}

// deleteRows deletes the rows that match where. It looks for one first: a
// deletion rewrites files even when nothing matches, which costs time and makes
// the next backup copy them again. Then it waits until earlier deletions have left
// room for one more.
func deleteRows(ctx context.Context, ch driver.Conn, table, where string, args ...any) error {
	ctx = erasureCtx(ctx)
	var found uint64
	err := ch.QueryRow(ctx, "SELECT count() FROM (SELECT 1 FROM "+table+" WHERE "+where+" LIMIT 1)", args...).Scan(&found)
	if err != nil {
		return fmt.Errorf("look for rows: %w", err)
	}
	if found == 0 {
		return nil
	}
	err = awaitRemovedParts(ctx, ch)
	if err != nil {
		return err
	}
	return ch.Exec(ctx, "DELETE FROM "+table+" WHERE "+where, args...) //nolint:wrapcheck // callers add the operation
}

// awaitRemovedParts waits while ClickHouse still holds too many parts that were
// replaced. It gives up after a while, because then something else keeps them, and
// deletions a minute apart do not add up. A ClickHouse of the operator's own may
// keep them for longer by its settings, and is not waited for.
func awaitRemovedParts(ctx context.Context, ch driver.Conn) error {
	for began := time.Now(); time.Since(began) < replacedPartsWait; {
		var tooMany uint8
		err := ch.QueryRow(ctx, `
			SELECT countIf(NOT active) > greatest(countIf(active) + {spare:Int64}, (
					SELECT intDiv(toInt64(value), {share:Int64}) FROM system.server_settings WHERE name = 'max_server_memory_usage'))
				AND (SELECT toInt64(value) FROM system.merge_tree_settings WHERE name = 'old_parts_lifetime') < {wait:Int64}
			FROM system.parts WHERE database = currentDatabase()`,
			db.Param("share", replacedPartShare), db.Param("spare", replacedPartsSpare), db.Param("wait", int(replacedPartsWait.Seconds()))).Scan(&tooMany)
		if err != nil {
			return fmt.Errorf("count replaced parts: %w", err)
		}
		if tooMany == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for replaced parts to go: %w", ctx.Err())
		case <-time.After(replacedPartsPoll):
		}
	}
	return nil
}

// DeleteProjectEvents removes everything ClickHouse holds for a project.
func DeleteProjectEvents(ctx context.Context, ch driver.Conn, projectID string) error {
	for _, table := range eventTables() {
		err := deleteRows(ctx, ch, table.name, "project_id = {projectID:UUID}", db.Param("projectID", projectID))
		if err != nil {
			return fmt.Errorf("delete project from %s: %w", table.name, err)
		}
	}
	return nil
}

// DeleteExpiredEvents removes a project's data older than the given number of
// days, except the profiles and links of users who still have events. It removes
// nothing for a number that cannot be meant: ClickHouse's dates begin in 1970, and
// an earlier one would turn into one far ahead.
func DeleteExpiredEvents(ctx context.Context, ch driver.Conn, projectID string, days int) error {
	if days <= 0 || days > policy.MaxRetentionDays {
		return nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.DateOnly)
	for _, table := range eventTables() {
		where := inProject + " AND " + table.date + " < {cutoff:Date}"
		if table.inUse != "" {
			where += " AND NOT (" + table.inUse + ")"
		}
		err := deleteRows(ctx, ch, table.name, where,
			db.Param("projectID", projectID), db.Param("cutoff", cutoff))
		if err != nil {
			return fmt.Errorf("delete expired rows from %s: %w", table.name, err)
		}
	}
	return nil
}

// DeleteOrphanedEvents removes data of projects the relational database does not
// have. Run it after restoring a backup, whose two databases may differ slightly.
// Pointed at an unrelated ClickHouse database, it deletes everything there.
func DeleteOrphanedEvents(ctx context.Context, sqlDB *sql.DB, ch driver.Conn) error {
	projects, err := NewProjectService(sqlDB).List(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(projects))
	for i := range projects {
		ids = append(ids, projects[i].ID)
	}
	for _, table := range eventTables() {
		err = deleteRows(ctx, ch, table.name, "toString(project_id) NOT IN {ids:Array(String)}", db.Param("ids", ids))
		if err != nil {
			return fmt.Errorf("delete orphaned rows from %s: %w", table.name, err)
		}
	}
	return nil
}

// Erasure is a recorded request to delete one user's data from a project.
type Erasure struct {
	RequestedAt time.Time `json:"requested_at"`
	// CompletedAt is nil while the deletion has not finished.
	CompletedAt *time.Time `json:"-"`
	ID          string     `json:"id"`
	ProjectID   string     `json:"project_id"`
	UserID      string     `json:"user_id"`
}

// ErasureService deletes users' data and keeps the audit log.
type ErasureService struct {
	db       *sql.DB
	ch       driver.Conn
	gate     *gate.Gate
	projects *ProjectService
	// Flush stores the events that are still in memory; nil when there are none.
	Flush func(ctx context.Context) error
	// record copies an erasure to the bucket; nil when there is none.
	record func(ctx context.Context, id string, body []byte) error
	// turn is held by whoever deletes. Erasures that arrive meanwhile line up in
	// waiting, and the next turn does them all.
	turn    chan struct{}
	waiting []erasing
	mu      sync.Mutex
}

// erasing is an erasure whose rows are to be deleted.
type erasing struct {
	*Erasure

	// until spares rows stored after it; zero spares none.
	until time.Time
	// done receives the outcome; nil when nobody listens.
	done chan error
}

// NewErasureService creates an erasure service. record, which may be nil, writes
// an erasure to the bucket, where a restore finds it even if this disk is lost.
func NewErasureService(sqlDB *sql.DB, ch driver.Conn, g *gate.Gate, projects *ProjectService, record func(ctx context.Context, id string, body []byte) error) *ErasureService {
	return &ErasureService{db: sqlDB, ch: ch, gate: g, projects: projects, record: record, turn: make(chan struct{}, 1)}
}

// ErasureResult says what an erasure did.
type ErasureResult struct {
	// Removed counts the user's events, devices, and profile.
	Removed uint64
	// WaitingForBucket means that losing this disk now would bring the user back,
	// because the bucket holds backups but could not take the erasure yet.
	WaitingForBucket bool
}

// Erase records an erasure, then deletes the user's data. The record comes first
// so a failed or interrupted deletion is retried by RetryPending, and so that a
// backup taken meanwhile holds either the record or no trace of the user. A user of
// whom nothing is stored leaves no record.
//
// What was received before the record is dropped when it is stored later, and an
// old profile is not carried into a newer one (see erasedSince). What arrives
// afterwards is new and may stay.
func (s *ErasureService) Erase(ctx context.Context, projectID, userID string) (ErasureResult, error) {
	var result ErasureResult
	if userID == "" {
		return result, ErrNoUserID
	}
	err := s.flush(ctx)
	if err != nil {
		return result, err
	}
	result.Removed, err = s.countUser(ctx, projectID, userID)
	if err != nil || result.Removed == 0 {
		return result, err
	}
	result.WaitingForBucket = s.record != nil
	e, err := s.begin(ctx, projectID, userID, result.WaitingForBucket)
	if err == nil {
		err = s.flush(ctx) // events of the user's devices that name no user
	}
	if err == nil {
		err = s.complete(ctx, &e)
	}
	if err != nil || !result.WaitingForBucket {
		return result, err
	}
	body, err := json.Marshal(&e)
	if err != nil {
		return result, fmt.Errorf("encode erasure: %w", err)
	}
	err = s.record(ctx, e.ID, body)
	if err != nil {
		log.Printf("Erasure %s is not in the bucket yet: %v", e.ID, err)
		return result, nil
	}
	result.WaitingForBucket = false
	return result, s.MarkErasureStored(ctx, e.ID)
}

// erasedSince returns when users were erased, for erasures that are not finished
// or were finished since a time. Data received up to then must not be stored.
func erasedSince(ctx context.Context, sqlDB *sql.DB, since time.Time) (map[userKey]time.Time, error) {
	erasures, err := ErasuresSince(ctx, sqlDB, since)
	if err != nil {
		return nil, err
	}
	erased := make(map[userKey]time.Time, len(erasures))
	for i := range erasures { // the last one counts
		erased[userKey{erasures[i].ProjectID, erasures[i].UserID}] = erasures[i].RequestedAt
	}
	return erased, nil
}

// WithoutErased leaves out events of users who were erased after the server
// received them.
func (s *ErasureService) WithoutErased(ctx context.Context, events []EnrichedEvent) ([]EnrichedEvent, error) {
	if len(events) == 0 {
		return events, nil
	}
	oldest := events[0].ReceivedAt
	for i := range events {
		if events[i].ReceivedAt.Before(oldest) {
			oldest = events[i].ReceivedAt
		}
	}
	erased, err := erasedSince(ctx, s.db, oldest)
	if err != nil || len(erased) == 0 {
		return events, err
	}
	return slices.DeleteFunc(slices.Clone(events), func(e EnrichedEvent) bool {
		at, ok := erased[userKey{e.ProjectID, e.UserID}]
		return ok && !e.ReceivedAt.After(at)
	}), nil
}

// PendingBucketErasures returns the erasures the bucket does not hold yet, by ID.
// Write each to the bucket as it is, then call MarkErasureStored. One that is
// there already is stored too: an earlier write may have failed only to answer.
func (s *ErasureService) PendingBucketErasures(ctx context.Context) (map[string][]byte, error) {
	erasures, err := queryErasures(ctx, s.db, "bucket_pending = 1")
	if err != nil {
		return nil, err
	}
	pending := make(map[string][]byte, len(erasures))
	for i := range erasures {
		pending[erasures[i].ID], err = json.Marshal(&erasures[i])
		if err != nil {
			return nil, fmt.Errorf("encode erasure: %w", err)
		}
	}
	return pending, nil
}

// MarkErasureStored notes that the bucket holds an erasure.
func (s *ErasureService) MarkErasureStored(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE gdpr_audit_log SET bucket_pending = 0 WHERE id = $1", id)
	if err != nil {
		return fmt.Errorf("mark erasure as stored: %w", err)
	}
	return nil
}

// CountWaitingForBucket returns how many erasures the bucket does not hold yet.
func (s *ErasureService) CountWaitingForBucket(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM gdpr_audit_log WHERE bucket_pending = 1").Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count pending erasures: %w", err)
	}
	return n, nil
}

// ReapplyErasures repeats the erasures that a restored backup, begun at since,
// may lack. recorded holds those that reached the bucket on their own, by the
// name of their object. One that ClickHouse refuses is left for RetryPending: it
// must not make a restore fail.
func ReapplyErasures(ctx context.Context, sqlDB *sql.DB, ch driver.Conn, since time.Time, recorded map[string][]byte) error {
	s := NewErasureService(sqlDB, ch, gate.New(), NewProjectService(sqlDB), nil)
	for name, body := range recorded {
		var e Erasure
		err := json.Unmarshal(body, &e)
		if err != nil || uuid.Validate(e.ID) != nil || uuid.Validate(e.ProjectID) != nil || e.UserID == "" {
			return fmt.Errorf("%w: %q", errErasureRecord, shorten(name, maxLabelBytes))
		}
		_, err = sqlDB.ExecContext(ctx, `
			INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (id) DO NOTHING
		`, e.ID, e.ProjectID, auditErasure, e.UserID, db.Millis(e.RequestedAt))
		if err != nil {
			return fmt.Errorf("restore erasure record: %w", err)
		}
	}
	erasures, err := ErasuresSince(ctx, sqlDB, since)
	if err != nil {
		return err
	}
	for i, err := range s.repeat(ctx, erasures) {
		e := &erasures[i]
		if _, refused := errors.AsType[*clickhouse.Exception](err); !refused {
			if err != nil {
				return err
			}
			continue
		}
		log.Printf("Erasure %s could not be repeated and will be tried again: %v", e.ID, db.LogText(err))
		_, err = sqlDB.ExecContext(ctx, "UPDATE gdpr_audit_log SET completed_at = NULL WHERE id = $1", e.ID)
		if err != nil {
			return fmt.Errorf("keep erasure for later: %w", err)
		}
	}
	return nil
}

// RecordExport notes in the audit log that a user's data was exported.
func (s *ErasureService) RecordExport(ctx context.Context, projectID, userID string) error {
	now := nowMillis()
	return s.audit(ctx, auditExport, &Erasure{
		ID: uuid.NewString(), ProjectID: projectID, UserID: userID, RequestedAt: now, CompletedAt: &now,
	}, false)
}

// PruneExports forgets exports from more than a year ago. Erasures are kept.
func (s *ErasureService) PruneExports(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM gdpr_audit_log WHERE action = $1 AND requested_at < $2",
		auditExport, db.Millis(time.Now().AddDate(-1, 0, 0)))
	if err != nil {
		return fmt.Errorf("prune export records: %w", err)
	}
	return nil
}

// RetryPending finishes erasures that were recorded but not completed, each on its
// own. The user may have returned since, so later data stays.
func (s *ErasureService) RetryPending(ctx context.Context) error {
	pending, err := queryErasures(ctx, s.db, "completed_at IS NULL")
	if err != nil {
		return err
	}
	var failed []error
	for i, err := range s.repeat(ctx, pending) {
		if err != nil {
			failed = append(failed, fmt.Errorf("erasure %s: %w", pending[i].ID, err))
		}
	}
	return errors.Join(failed...)
}

// repeat finishes recorded erasures and returns the outcome of each.
func (s *ErasureService) repeat(ctx context.Context, erasures []Erasure) []error {
	outcomes := make([]error, 0, len(erasures))
	for some := range slices.Chunk(erasures, maxErasuresAtOnce) {
		batch := make([]erasing, len(some))
		for i := range some {
			batch[i] = erasing{Erasure: &some[i], until: some[i].RequestedAt}
		}
		select {
		case s.turn <- struct{}{}:
			outcomes = append(outcomes, s.completeAll(ctx, func() []erasing { return batch })...)
			<-s.turn
		case <-ctx.Done(): // the server stops
			for range some {
				outcomes = append(outcomes, fmt.Errorf("wait for other erasures: %w", ctx.Err()))
			}
		}
	}
	return outcomes
}

func (s *ErasureService) flush(ctx context.Context) error {
	if s.Flush == nil {
		return nil
	}
	err := s.Flush(ctx)
	if err != nil {
		return fmt.Errorf("store events before an erasure: %w", err)
	}
	return nil
}

// begin records an erasure while nothing is being stored. So rows from before it
// have an earlier time, and whatever is stored later can take it into account.
func (s *ErasureService) begin(ctx context.Context, projectID, userID string, bucketPending bool) (Erasure, error) {
	resume := s.projects.PauseWrites()
	defer resume()
	// The next millisecond, because everything received in this one came before.
	e := Erasure{ID: uuid.NewString(), ProjectID: projectID, UserID: userID, RequestedAt: nowMillis().Add(time.Millisecond)}
	err := s.audit(ctx, auditErasure, &e, bucketPending)
	return e, err
}

func (s *ErasureService) audit(ctx context.Context, action string, e *Erasure, bucketPending bool) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO gdpr_audit_log (id, project_id, action, user_id, requested_at, completed_at, bucket_pending)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, e.ID, e.ProjectID, action, e.UserID, db.Millis(e.RequestedAt), db.NullMillis(e.CompletedAt), bucketPending)
	if err != nil {
		return fmt.Errorf("record %s: %w", action, err)
	}
	return nil
}

func (s *ErasureService) countUser(ctx context.Context, projectID, userID string) (uint64, error) {
	ctx = erasureCtx(ctx)
	rows, err := findUserRows(ctx, s.ch, projectID, userID, time.Time{})
	if err != nil {
		return 0, err
	}
	var total uint64
	for table, where := range map[string]string{
		tableByUser: rows.events, tableLinks: rows.links, tableProfiles: rows.profile,
	} {
		var n uint64
		err = s.ch.QueryRow(ctx, "SELECT count() FROM "+table+" FINAL WHERE "+where, rows.args...).Scan(&n)
		if err != nil {
			return 0, fmt.Errorf("count rows in %s: %w", table, err)
		}
		total += n
	}
	return total, nil
}

// complete deletes what was stored about a user until the erasure was requested,
// together with the other erasures that are waiting: ClickHouse copies the list of
// files of every part of a table for each deletion, however little it deletes.
func (s *ErasureService) complete(ctx context.Context, e *Erasure) error {
	done := make(chan error, 1)
	s.mu.Lock()
	s.waiting = append(s.waiting, erasing{Erasure: e, until: e.RequestedAt, done: done})
	s.mu.Unlock()
	for {
		select {
		case err := <-done:
			return err
		case s.turn <- struct{}{}:
			// The others must not fail because this caller gives up.
			s.completeAll(context.WithoutCancel(ctx), s.takeWaiting)
			<-s.turn
		}
	}
}

func (s *ErasureService) takeWaiting() []erasing {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := min(len(s.waiting), maxErasuresAtOnce)
	batch := s.waiting[:n:n]
	s.waiting = s.waiting[n:]
	return batch
}

// completeAll finishes the erasures that take returns once deletions may begin. If
// that fails, it tries each on its own, so that one cannot hold up the others.
func (s *ErasureService) completeAll(ctx context.Context, take func() []erasing) []error {
	leave, err := s.gate.Delete(ctx)
	if err == nil {
		defer leave()
	}
	batch := take()
	entered := err == nil
	if entered {
		err = s.completeBatch(ctx, batch)
	}
	outcomes := make([]error, len(batch))
	for i := range batch {
		outcomes[i] = err
		if err != nil && entered && len(batch) > 1 {
			outcomes[i] = s.completeBatch(ctx, batch[i:i+1])
		}
		if batch[i].done != nil {
			batch[i].done <- outcomes[i]
		}
	}
	return outcomes
}

func (s *ErasureService) completeBatch(ctx context.Context, batch []erasing) error {
	err := applyErasures(ctx, s.ch, batch)
	if err != nil {
		return err
	}
	for i := range batch {
		_, err = s.db.ExecContext(ctx, "UPDATE gdpr_audit_log SET completed_at = $1 WHERE id = $2", db.Millis(time.Now()), batch[i].ID)
		if err != nil {
			return fmt.Errorf("complete erasure: %w", err)
		}
	}
	return nil
}

// ErasuresSince returns erasures that a backup begun at since may not contain:
// those completed after it began and those still pending, oldest first.
func ErasuresSince(ctx context.Context, sqlDB *sql.DB, since time.Time) ([]Erasure, error) {
	return queryErasures(ctx, sqlDB, "completed_at IS NULL OR completed_at >= $2", db.Millis(since))
}

func queryErasures(ctx context.Context, sqlDB *sql.DB, where string, args ...any) ([]Erasure, error) {
	//nolint:gosec // where is a constant in every caller
	rows, err := sqlDB.QueryContext(ctx, `
		SELECT id, project_id, user_id, requested_at, completed_at FROM gdpr_audit_log
		WHERE action = $1 AND (`+where+`) ORDER BY requested_at
	`, append([]any{auditErasure}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("list erasures: %w", err)
	}
	defer rows.Close()

	erasures := []Erasure{}
	for rows.Next() {
		var e Erasure
		scanErr := rows.Scan(&e.ID, &e.ProjectID, &e.UserID, db.ScanTime(&e.RequestedAt), db.ScanNullTime(&e.CompletedAt))
		if scanErr != nil {
			return nil, fmt.Errorf("scan erasure: %w", scanErr)
		}
		erasures = append(erasures, e)
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return nil, fmt.Errorf("iterate erasures: %w", rowsErr)
	}
	return erasures, nil
}

// userRows holds the conditions for a user's rows, by how a table names them.
type userRows struct {
	// devices selects the devices whose latest user this is.
	devices string
	// named are the user's events, and unnamed what their devices sent without a user:
	// queries count it as this user's. events is both.
	named, unnamed, events string
	profile, links         string
	args                   []any
	hasDevices             bool
}

// findUserRows looks at rows stored until a time, or at all if it is zero.
func findUserRows(ctx context.Context, ch driver.Conn, projectID, userID string, until time.Time) (*userRows, error) {
	stored := func(string) string { return "" }
	r := &userRows{args: []any{db.Param("projectID", projectID), db.Param("userID", userID)}}
	if !until.IsZero() {
		stored = func(column string) string { return " AND " + column + " <= fromUnixTimestamp64Milli({until:Int64})" }
		r.args = append(r.args, db.Param("until", db.Millis(until)))
	}
	r.profile = inProject + " AND user_id = {userID:String}" + stored("updated_at")
	r.links = r.profile
	r.named = inProject + " AND user_id = {userID:String}" + stored(eventWritten)
	r.events = r.named
	r.devices = "SELECT device_id FROM device_user_map WHERE " + inProject + " AND device_id != ''" + stored("updated_at") +
		" GROUP BY device_id HAVING argMax(user_id, updated_at) = {userID:String}"

	r.unnamed = inProject + " AND user_id = '' AND device_id IN (" + r.devices + ")" + stored(eventWritten)

	var devices uint64
	err := ch.QueryRow(ctx, "SELECT count() FROM ("+r.devices+")", r.args...).Scan(&devices)
	if err != nil {
		return nil, fmt.Errorf("find user's devices: %w", err)
	}
	if devices > 0 { // the wider condition still prunes events_by_user's (project_id, user_id) primary key
		r.hasDevices = true
		r.events = inProject + " AND user_id IN ({userID:String}, '') AND ((" + r.named + ") OR (" + r.unnamed + "))"
	}
	return r, nil
}

// ApplyErasure deletes from ClickHouse what was stored about a user until a time,
// or everything if it is zero.
func ApplyErasure(ctx context.Context, ch driver.Conn, e *Erasure, until time.Time) error {
	return applyErasures(ctx, ch, []erasing{{Erasure: e, until: until}})
}

// erasedRows are the users or devices whose rows go, each with the time until which.
type erasedRows map[userKey]int64

// add keeps the later time of one that is there already.
func (r erasedRows) add(projectID, id string, until time.Time) {
	millis := int64(math.MaxInt64)
	if !until.IsZero() {
		millis = db.Millis(until)
	}
	key := userKey{strings.ToLower(projectID), id}
	r[key] = max(r[key], millis)
}

// where selects their rows, by the column that names them and the one that says
// when a row was stored. The names of the parameters begin with prefix.
//
// The values are lists, not queries: ClickHouse would run a query in the condition
// of a deletion again for every part.
func (r erasedRows) where(prefix, column, stored string) (condition string, args []any) {
	var projects []string
	ids, keys, untils := make([]string, 0, len(r)), make([]string, 0, len(r)), make([]string, 0, len(r))
	for key, until := range r {
		ids, keys, untils = append(ids, key.userID), append(keys, key.projectID+key.userID), append(untils, strconv.FormatInt(until, 10))
		if !slices.Contains(projects, key.projectID) {
			projects = append(projects, key.projectID)
		}
	}
	list := func(name, kind string) string { return "{" + prefix + name + ":Array(" + kind + ")}" }
	return "project_id IN " + list("projects", "UUID") + " AND " + column + " IN " + list("ids", "String") +
			" AND toUnixTimestamp64Milli(" + stored + ") <= transform(concat(toString(project_id), " + column + "), " +
			list("keys", "String") + ", arrayMap(x -> toInt64(x), " + list("untils", "String") + "), toInt64(0))",
		[]any{
			db.Param(prefix+"projects", projects), db.Param(prefix+"ids", ids),
			db.Param(prefix+"keys", keys), db.Param(prefix+"untils", untils),
		}
}

// applyErasures deletes the rows of several users with one deletion for each table,
// or a few when they have very many devices.
func applyErasures(ctx context.Context, ch driver.Conn, batch []erasing) error {
	if len(batch) == 0 {
		return nil
	}
	users := erasedRows{}
	devices := []erasedRows{{}}
	for i := range batch {
		e := &batch[i]
		users.add(e.ProjectID, e.UserID, e.until)
		ids, err := userDevices(ctx, ch, e)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if len(devices[len(devices)-1]) >= maxDevicesAtOnce {
				devices = append(devices, erasedRows{})
			}
			devices[len(devices)-1].add(e.ProjectID, id, e.until)
		}
	}
	remove := func(table, where string, args ...any) error {
		err := deleteRows(ctx, ch, table, where, args...)
		if err != nil {
			return fmt.Errorf("erase users from %s: %w", table, err)
		}
		return nil
	}

	events, args := users.where("user_", "user_id", eventWritten)
	for _, some := range devices {
		if len(some) > 0 { // the wider condition cannot use the index of users
			unnamed, more := some.where("device_", "device_id", eventWritten)
			events, args = "(("+events+") OR (user_id = '' AND "+unnamed+"))", append(args, more...)
		}
		// Resolve affected sessions once via events_by_user (primary key on user_id)
		// rather than embedding a subquery that ClickHouse re-runs for every sessions_agg part.
		err := deleteErasedSessions(ctx, ch, events, args)
		for _, table := range []string{"events", tableByUser, "choice_exposures"} {
			if err == nil {
				err = remove(table, events, args...)
			}
		}
		if err != nil {
			return err
		}
		events, args = users.where("user_", "user_id", eventWritten)
	}

	profiles, args := users.where("user_", "user_id", "updated_at")
	err := remove(tableProfiles, profiles, args...)
	// Links go last, because they show which events are the user's when an interrupted
	// erasure is tried again. First those of other users to the same devices: the one
	// before would otherwise count as the device's user again.
	links, args := users.where("user_", "user_id", "updated_at")
	for _, some := range devices {
		if err != nil || len(some) == 0 {
			break
		}
		all, more := some.where("device_", "device_id", "updated_at")
		err = remove(tableLinks, all+" AND NOT ("+links+")", append(slices.Clone(args), more...)...)
	}
	if err != nil {
		return err
	}
	return remove(tableLinks, links, args...)
}

// deleteErasedSessions deletes the sessions of erased events. It reads their IDs a
// page at a time, because a user can have very many, and in a subquery ClickHouse
// would look for the events again for each part of sessions_agg.
func deleteErasedSessions(ctx context.Context, ch driver.Conn, eventsWhere string, args []any) error {
	var afterProject, afterSession string
	for {
		var projects, sessions []string
		err := ch.QueryRow(erasureCtx(ctx), `
			SELECT groupArray(project), groupArray(session_id) FROM (
				SELECT DISTINCT toString(project_id) AS project, session_id FROM `+tableByUser+`
				WHERE `+eventsWhere+` AND session_id != ''
					AND (toString(project_id), session_id) > ({afterProject:String}, {afterSession:String})
				ORDER BY project, session_id LIMIT {page:UInt32}
			)`,
			append(slices.Clone(args), db.Param("afterProject", afterProject), db.Param("afterSession", afterSession), db.Param("page", maxDevicesAtOnce))...,
		).Scan(&projects, &sessions)
		if err != nil {
			return fmt.Errorf("find sessions of erased users: %w", err)
		}
		byProject := map[string][]string{}
		for i, project := range projects {
			byProject[project] = append(byProject[project], sessions[i])
		}
		for project, ids := range byProject {
			err = deleteRows(ctx, ch, "sessions_agg", inProject+" AND session_id IN {sessions:Array(String)}",
				db.Param("projectID", project), db.Param("sessions", ids))
			if err != nil {
				return fmt.Errorf("erase users from sessions_agg: %w", err)
			}
		}
		if len(projects) < maxDevicesAtOnce {
			return nil
		}
		afterProject, afterSession = projects[len(projects)-1], sessions[len(sessions)-1]
	}
}

// userDevices returns the devices whose latest user is the erased one.
func userDevices(ctx context.Context, ch driver.Conn, e *erasing) ([]string, error) {
	ctx = erasureCtx(ctx)
	rows, err := findUserRows(ctx, ch, e.ProjectID, e.UserID, e.until)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = ch.QueryRow(ctx, "SELECT groupArray(device_id) FROM ("+rows.devices+")", rows.args...).Scan(&ids)
	if err != nil {
		return nil, fmt.Errorf("list user's devices: %w", err)
	}
	return ids, nil
}
