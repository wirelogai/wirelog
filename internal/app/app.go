// Package app builds the WireLog server out of its databases and settings.
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"wirelog/internal/auth"
	"wirelog/internal/buffer"
	"wirelog/internal/config"
	"wirelog/internal/db"
	"wirelog/internal/gate"
	"wirelog/internal/handler"
	"wirelog/internal/policy"
	"wirelog/internal/ratelimit"
	"wirelog/internal/retention"
	"wirelog/internal/service"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// DatabaseFile is the relational database's name within the data directory.
const DatabaseFile = "wirelog.db"

const (
	flushRetryInterval = 500 * time.Millisecond
	// bufferBytes bounds the events held in memory while ClickHouse is slow or away.
	bufferBytes = 64 << 20
)

// Options is what New builds the server from.
type Options struct {
	Config *config.Config
	// Backups is nil when backups are not set up.
	Backups Backups
	// Gate is the one backups hold. Nil means nothing else holds it.
	Gate *gate.Gate
	// IngestReady is called for every /track and /identify request, so it must be
	// cheap. While it returns an error, such as when the disk is nearly full, they
	// answer 503 and accept nothing. Nil means always ready.
	IngestReady func() error
	// ClickHouseDSN is the connection that may write.
	ClickHouseDSN string
	// QueryDSN connects as a user that can only read this database. It may be
	// empty only in development, when Config.ClickHouseURL is set.
	QueryDSN string
	// PolicyTTL is how long policies are cached; zero means a minute.
	PolicyTTL time.Duration
}

// Backups is what the server needs from the backup manager.
type Backups interface {
	handler.Backups
	// RecordErasure keeps an erasure where a restore will find it.
	RecordErasure(ctx context.Context, id string, body []byte) error
}

// App is a running server without its listener. It serves HTTP itself.
type App struct {
	DB        *sql.DB
	CH        driver.Conn
	QueryCH   driver.Conn
	Projects  *service.ProjectService
	Tokens    *service.TokenService
	Instance  *service.InstanceService
	Policies  *policy.Cache
	Usage     *service.UsageService
	Erasures  *service.ErasureService
	Identity  *service.IdentityService
	Retention *retention.Worker
	Buffer    *buffer.FlushBuffer[service.EnrichedEvent]

	gate       *gate.Gate
	router     http.Handler
	queries    *handler.QueryHandler
	stopWorker context.CancelFunc
	worker     sync.WaitGroup
}

var errQueryDSN = errors.New("a read-only ClickHouse connection is required for queries")

// New connects to the databases, migrates them, and starts background work.
// Call Close when requests have stopped.
func New(ctx context.Context, opts *Options) (*App, error) {
	if opts.QueryDSN == "" && opts.Config.ClickHouseURL == "" {
		return nil, errQueryDSN
	}
	a := &App{gate: opts.Gate}
	if a.gate == nil {
		a.gate = gate.New()
	}
	err := a.connect(ctx, opts)
	if err != nil {
		return nil, errors.Join(err, a.closeDatabases())
	}

	a.Projects = service.NewProjectService(a.DB)
	a.Tokens = service.NewTokenService(a.DB)
	a.Instance = service.NewInstanceService(a.DB)
	a.Usage = service.NewUsageService(a.DB)
	var recordErasure func(ctx context.Context, id string, body []byte) error
	if opts.Backups != nil {
		recordErasure = opts.Backups.RecordErasure
	}
	a.Erasures = service.NewErasureService(a.DB, a.CH, a.gate, a.Projects, recordErasure)
	a.Identity = service.NewIdentityService(a.DB, a.CH, a.gate, a.Projects)
	policyTTL := opts.PolicyTTL
	if policyTTL == 0 {
		policyTTL = policy.DefaultTTL
	}
	a.Policies = policy.NewCache(a.DB, policyTTL)

	sessionKey, err := a.Instance.SessionKey(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("load session key: %w", err), a.closeDatabases())
	}
	addressKey, err := a.Instance.AddressKey(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("load address key: %w", err), a.closeDatabases())
	}

	flushEvery := time.Duration(opts.Config.BufferFlushMs) * time.Millisecond
	a.Buffer = buffer.New(
		buffer.Limits{Batch: opts.Config.BufferMaxSize, Bytes: bufferBytes, Interval: flushEvery},
		(*service.EnrichedEvent).Size, a.storeEvents)
	a.Erasures.Flush = a.Buffer.Flush
	a.Retention = &retention.Worker{Projects: a.Projects, Policies: a.Policies, Erasures: a.Erasures, CH: a.CH, Gate: a.gate}
	a.router = a.routes(opts, auth.NewAdmin(sessionKey, opts.Config.AdminPassword, a.Instance), addressKey, ratelimit.New())

	// Release startup-only allocations (notably the 64 MiB Argon2id working
	// buffer in auth.NewAdmin) so an idle server starts near its live heap
	// instead of holding startup garbage until the first periodic GC.
	debug.FreeOSMemory()

	workerCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	a.stopWorker = stop
	a.worker.Go(func() { a.Retention.Run(workerCtx) })
	a.worker.Go(func() { runIdleMemoryTrimmer(workerCtx) })
	return a, nil
}

// ServeHTTP implements http.Handler.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.router.ServeHTTP(w, r) }

// Close writes buffered events, waits for background work, and disconnects. It
// keeps trying to write events until ctx ends.
func (a *App) Close(ctx context.Context) error {
	a.stopWorker()
	err := a.Buffer.Shutdown(ctx)
	for err != nil && ctx.Err() == nil {
		log.Printf("write %d buffered events: %v", a.Buffer.Len(), db.LogText(err))
		select {
		case <-ctx.Done():
		case <-time.After(flushRetryInterval):
			err = a.Buffer.Flush(ctx)
		}
	}
	if err != nil {
		err = fmt.Errorf("%d buffered events were not written: %w", a.Buffer.Len(), err)
	}
	a.queries.Wait()
	a.worker.Wait()
	return errors.Join(err, a.closeDatabases())
}

func (a *App) connect(ctx context.Context, opts *Options) error {
	var err error
	a.DB, err = db.OpenSQLite(ctx, filepath.Join(opts.Config.DataDir, DatabaseFile))
	if err != nil {
		return fmt.Errorf("open relational database: %w", err)
	}
	a.CH, err = db.ConnectClickHouse(ctx, opts.ClickHouseDSN)
	if err != nil {
		return fmt.Errorf("connect to ClickHouse: %w", err)
	}
	a.QueryCH = a.CH
	if opts.QueryDSN != "" {
		a.QueryCH, err = db.ConnectClickHouse(ctx, opts.QueryDSN)
		if err != nil {
			return fmt.Errorf("connect to ClickHouse for queries: %w", err)
		}
	}
	err = db.Migrate(ctx, a.DB, a.CH)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

// storeEvents returns the events to try again when it fails.
func (a *App) storeEvents(ctx context.Context, events []service.EnrichedEvent) ([]service.EnrichedEvent, error) {
	leave, err := a.gate.Insert(ctx)
	if err != nil {
		return events, err //nolint:wrapcheck // the gate says what it waited for
	}
	defer leave()
	ids := make([]string, len(events))
	for i := range events {
		ids[i] = events[i].ProjectID
	}
	live, release, err := a.Projects.HoldWrites(ctx, ids)
	if err != nil {
		return events, err //nolint:wrapcheck // the service adds the operation
	}
	defer release()
	allLive := true
	for _, ok := range live {
		if !ok {
			allLive = false
			break
		}
	}
	kept := events
	if !allLive {
		// The buffer may need the full batch again, so it stays as it is.
		kept = make([]service.EnrichedEvent, 0, len(events))
		for i := range events {
			if live[events[i].ProjectID] {
				kept = append(kept, events[i])
			}
		}
	}
	kept, err = a.Erasures.WithoutErased(ctx, kept)
	if err != nil {
		return events, err //nolint:wrapcheck // the service adds the operation
	}
	stored, left, err := service.InsertEvents(ctx, a.CH, kept)
	if err != nil {
		log.Printf("store %d events, will try again: %v", len(left), db.LogText(err))
	}
	identityErr := a.Identity.ApplyEvents(ctx, stored)
	if identityErr != nil {
		log.Printf("update users from events: %v", identityErr) // the events are stored
	}
	usageErr := a.Usage.AddEvents(ctx, stored)
	if usageErr != nil {
		log.Printf("count events: %v", usageErr) // the events are stored; do not insert them again
	}
	return left, err //nolint:wrapcheck // InsertEvents adds the operation
}

func (a *App) closeDatabases() error {
	var errs []error
	if a.QueryCH != nil && a.QueryCH != a.CH {
		errs = append(errs, a.QueryCH.Close())
	}
	if a.CH != nil {
		errs = append(errs, a.CH.Close())
	}
	if a.DB != nil {
		errs = append(errs, a.DB.Close())
	}
	return errors.Join(errs...)
}
