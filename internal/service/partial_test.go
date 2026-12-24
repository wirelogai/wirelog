package service

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"wirelog/internal/db"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeConn is a ClickHouse that has no rows and answers each insert as told.
type fakeConn struct {
	driver.Conn

	// insert gets the second column of the rows, which is the insert or user ID.
	insert func(ids []string) error
	stored []string
}

type fakeBatch struct {
	driver.Batch

	conn *fakeConn
	ids  []string
}

type noRows struct{ driver.Rows }

func (noRows) Next() bool   { return false }
func (noRows) Err() error   { return nil }
func (noRows) Close() error { return nil }

func (c *fakeConn) Query(context.Context, string, ...any) (driver.Rows, error) { return noRows{}, nil }

func (c *fakeConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return &fakeBatch{conn: c}, nil
}

func (b *fakeBatch) Append(values ...any) error {
	b.ids = append(b.ids, fmt.Sprint(values[1]))
	return nil
}

func (b *fakeBatch) Send() error {
	err := b.conn.insert(b.ids)
	if err == nil {
		b.conn.stored = append(b.conn.stored, b.ids...)
	}
	return err
}

func (b *fakeBatch) Close() error { return nil }

func numbered(n int) []EnrichedEvent {
	events := make([]EnrichedEvent, n)
	for i := range events {
		events[i].InsertID = strconv.Itoa(i)
	}
	return events
}

func insertIDs(events []EnrichedEvent) []string {
	ids := make([]string, len(events))
	for i := range events {
		ids[i] = events[i].InsertID
	}
	return ids
}

// The codes of ClickHouse 26.8 that a fault of the server can cause while it stores
// events: such a fault must not cost any.
func TestInsertEvents_PassingFaults(t *testing.T) {
	for name, code := range map[string]int32{
		"SYSTEM_ERROR": 425, "KEEPER_EXCEPTION": 999, "POCO_EXCEPTION": 1000, "STD_EXCEPTION": 1001, "UNKNOWN_EXCEPTION": 1002,
		"MEMORY_LIMIT_EXCEEDED": 241, "MEMORY_RESERVATION_FAILED": 778, "RESOURCE_LIMIT_EXCEEDED": 776, "NOT_ENOUGH_SPACE": 243,
		"CANNOT_FSYNC": 204, "CANNOT_WRITE_TO_FILE": 294, "CANNOT_CREATE_FILE": 586, "CANNOT_CREATE_DIRECTORY": 172, "CANNOT_CLOSE_FILE": 77,
		"TOO_SLOW": 160, "PTHREAD_ERROR": 411, "DEADLOCK_AVOIDED": 473, "THREAD_WAS_CANCELED": 677, "SERVER_OVERLOADED": 745,
		"CANNOT_READ_FROM_SOCKET": 95, "NO_FREE_CONNECTION": 203, "TCP_CONNECTION_LIMIT_REACHED": 749,
		"TABLE_IS_DROPPED": 218, "TABLE_IS_BEING_RESTARTED": 733, "PART_IS_TEMPORARILY_LOCKED": 384, "TABLE_IS_READ_ONLY": 242,
	} {
		conn := &fakeConn{insert: func(ids []string) error { // one event is bad, and the fault hits the second half
			switch {
			case slices.Contains(ids, "7"):
				return &clickhouse.Exception{Code: code}
			case slices.Contains(ids, "1"):
				return &clickhouse.Exception{Code: 469}
			}
			return nil
		}}
		// The whole batch fails for the event, so that it is split.
		whole := conn.insert
		conn.insert = func(ids []string) error {
			if len(ids) == 8 {
				return &clickhouse.Exception{Code: 469}
			}
			return whole(ids)
		}
		stored, left, err := InsertEvents(t.Context(), conn, numbered(8))
		require.Error(t, err, name)
		assert.Equal(t, []string{"0", "2", "3"}, insertIDs(stored), name)
		assert.Equal(t, []string{"1", "4", "5", "6", "7"}, insertIDs(left), name)
		assert.Equal(t, conn.stored, insertIDs(stored), "nothing that is stored is sent again")
	}
}

func TestInsertEvents_DropsOnlyRefusedEvents(t *testing.T) {
	conn := &fakeConn{insert: func(ids []string) error {
		if slices.Contains(ids, "2") || slices.Contains(ids, "5") {
			return &clickhouse.Exception{Code: 469}
		}
		return nil
	}}
	stored, left, err := InsertEvents(t.Context(), conn, numbered(7))
	require.NoError(t, err)
	assert.Empty(t, left)
	assert.Equal(t, []string{"0", "1", "3", "4", "6"}, insertIDs(stored))

	conn.insert = func([]string) error { return &clickhouse.Exception{Code: 469} }
	stored, left, err = InsertEvents(t.Context(), conn, numbered(3))
	require.Error(t, err)
	assert.Empty(t, stored)
	assert.Len(t, left, 3, "a server that stores nothing at all is at fault")
}

// Changes are stored in groups. A client whose change is stored must not hear that it
// failed, because it would send it again.
func TestProfiles_AFailedGroupLeavesOthersDone(t *testing.T) {
	sqlDB, err := db.OpenSQLite(t.Context(), t.TempDir()+"/test.db")
	require.NoError(t, err)
	defer sqlDB.Close()
	_, err = sqlDB.ExecContext(t.Context(), `CREATE TABLE gdpr_audit_log (id, project_id, user_id, action, requested_at, completed_at)`)
	require.NoError(t, err)
	conn := &fakeConn{insert: func(ids []string) error {
		if slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(id, "late") }) {
			return &clickhouse.Exception{Code: 241}
		}
		return nil
	}}
	s := &IdentityService{db: sqlDB, ch: conn}
	change := func(user string) *profileChange {
		now := time.Now()
		return &profileChange{projectID: "p", userID: user, receivedAt: now, from: now, to: now, setOnce: readProperties(map[string]any{"a": 1})}
	}
	first := make([]*profileChange, profilesPerQuery)
	for i := range first {
		first[i] = change("user" + strconv.Itoa(i))
	}
	s.waiting = first // other callers', which are waiting
	late := change("late")
	require.Error(t, s.apply(t.Context(), late))
	require.Error(t, late.refused)
	for _, c := range first {
		require.True(t, c.done)
		require.NoError(t, c.refused)
	}
	require.NoError(t, s.apply(t.Context(), first...))
}
