package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// One query may use half of ClickHouse's memory, and its answer is built in this
// process, which also accepts events. So few run at once and answers are bounded.
const (
	queriesAtOnce        = 4
	queriesAtOnceLowMem  = 1
	queriesAtOnceProject = 2
	querySlotWait        = 20 * time.Second
	maxResultRows        = 10_000
	maxResultBytes       = 10 << 20
)

// queryError is a failure that the caller can do something about.
type queryError struct {
	message string
	status  int
}

func (e *queryError) Error() string { return e.message }

var (
	errTooManyRows     = &queryError{"the result has more than 10,000 rows. Group by fields with fewer values, or shorten the time range", http.StatusBadRequest}
	errResultTooLarge  = &queryError{"the result is larger than 10 MB. Ask for fewer rows with limit, or count by the fields you need instead of using list", http.StatusBadRequest}
	errQueryMemory     = &queryError{"the query needs too much memory. Shorten the time range, or group by fewer fields", http.StatusBadRequest}
	errQueryMemoryBusy = &queryError{"the query needs more memory than is free right now. Shorten the time range, group by fewer fields, or try again in a few seconds", http.StatusServiceUnavailable}
	errQueryTooBig     = &queryError{"the query has too many conditions. Use in (...) for a list of values, or several queries", http.StatusBadRequest}
	errQueryRegexp     = &queryError{"invalid regular expression after ~ or !~", http.StatusBadRequest}
	errQueryTimeout    = &queryError{"query timed out. Shorten the time range, or group by fewer fields", http.StatusGatewayTimeout}
	errQueryBusy       = &queryError{"too many queries are running. Try again in a few seconds", http.StatusTooManyRequests}
)

// explainQueryError finds the reason for a failed query. Anything it doesn't
// know stays as it is and isn't shown to the caller.
func explainQueryError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errQueryTimeout
	}
	exception, ok := errors.AsType[*clickhouse.Exception](err)
	if !ok {
		return err
	}
	switch exception.Code {
	case 159, 160: // TIMEOUT_EXCEEDED, TOO_SLOW
		return errQueryTimeout
	case 167, 168: // TOO_DEEP_AST, TOO_BIG_AST
		return errQueryTooBig
	case 202: // TOO_MANY_SIMULTANEOUS_QUERIES
		return errQueryBusy
	case 241: // MEMORY_LIMIT_EXCEEDED
		if strings.Contains(exception.Message, "(for user)") || strings.Contains(exception.Message, "(total)") {
			return errQueryMemoryBusy
		}
		return errQueryMemory
	case 396: // TOO_MANY_ROWS_OR_BYTES
		if strings.Contains(exception.Message, "temporary files") { // what did not fit in memory
			return errQueryMemory
		}
		if strings.Contains(exception.Message, "max rows") {
			return errTooManyRows
		}
		return errResultTooLarge
	case 427: // CANNOT_COMPILE_REGEXP
		return errQueryRegexp
	}
	return err
}

// resultSize counts what a result holds while it is read.
type resultSize struct{ rows, bytes int }

func (s *resultSize) add(row map[string]any) error {
	s.rows++
	if s.rows > maxResultRows {
		return errTooManyRows
	}
	for _, value := range row {
		switch value := value.(type) {
		case string:
			s.bytes += len(value)
		case []string:
			for _, item := range value {
				s.bytes += len(item)
			}
		case map[string]string:
			for key, item := range value {
				s.bytes += len(key) + len(item)
			}
		}
	}
	if s.bytes > maxResultBytes {
		return errResultTooLarge
	}
	return nil
}

// querySlots lets a few queries run at once, and no project use them all.
type querySlots struct {
	projects map[string]*projectSlots
	server   chan struct{}
	mu       sync.Mutex
}

type projectSlots struct {
	slots chan struct{}
	users int
}

// acquire waits a moment for a free slot. The caller must call release.
func (s *querySlots) acquire(ctx context.Context, projectID string) (release func(), err error) {
	return s.acquireWithLimit(ctx, projectID, queriesAtOnce)
}

func (s *querySlots) acquireWithLimit(ctx context.Context, projectID string, serverSlots int) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, querySlotWait)
	defer cancel()
	project := s.join(projectID, serverSlots)
	select {
	case project.slots <- struct{}{}:
	case <-ctx.Done():
		s.leave(projectID)
		return nil, errQueryBusy
	}
	select {
	case s.server <- struct{}{}:
	case <-ctx.Done():
		<-project.slots
		s.leave(projectID)
		return nil, errQueryBusy
	}
	return func() {
		<-s.server
		<-project.slots
		s.leave(projectID)
	}, nil
}

func (s *querySlots) join(projectID string, serverSlots int) *projectSlots {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.projects == nil {
		s.projects = map[string]*projectSlots{}
		s.server = make(chan struct{}, serverSlots)
	}
	project := s.projects[projectID]
	if project == nil {
		project = &projectSlots{slots: make(chan struct{}, queriesAtOnceProject)}
		s.projects[projectID] = project
	}
	project.users++
	return project
}

func (s *querySlots) leave(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project := s.projects[projectID]
	project.users--
	if project.users == 0 {
		delete(s.projects, projectID)
	}
}
