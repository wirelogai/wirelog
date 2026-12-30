package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"wirelog/internal/app"
	"wirelog/internal/backup"
	"wirelog/internal/chserver"
	"wirelog/internal/config"
	"wirelog/internal/db"
	"wirelog/internal/gate"
	"wirelog/internal/instance"
	"wirelog/internal/secret"

	"github.com/google/uuid"
)

// The parts of a stop take these long at most, one after the other. Together
// they stay under the documented 60 s, so that the bucket is always released.
const (
	drainTimeout  = 10 * time.Second
	backupTimeout = 10 * time.Second
	flushTimeout  = 15 * time.Second
	stopCHTimeout = 10 * time.Second
)

var (
	errRefused     = errors.New("refusing to start")
	errBackupStuck = errors.New("a backup did not stop in time")
	errCloseStuck  = errors.New("the databases did not close in time")
)

type supervisor struct {
	cfg      *config.Config
	redactor *secret.Redactor
	front    *front
	// Tests act at the steps of the first and shorten the second.
	failpoint backup.Failpoint
	drainFor  time.Duration
}

func newSupervisor(cfg *config.Config, redactor *secret.Redactor) *supervisor {
	return &supervisor{cfg: cfg, redactor: redactor, front: newFront(), drainFor: drainTimeout, failpoint: testFailpoint()}
}

// run returns nil after a requested stop, and an error for everything that
// should make the container exit with a failure.
func (s *supervisor) run(ctx context.Context) (err error) {
	servers, served, err := s.listen(ctx)
	if err != nil {
		return err
	}
	drain := func() {
		// A new context: the one that ended is why we are draining.
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.drainFor)
		defer cancel()
		var wg sync.WaitGroup
		for _, server := range servers {
			wg.Go(func() {
				drainErr := server.Shutdown(drainCtx)
				if drainErr != nil {
					// Whoever is still sending gets no answer, and so sends again
					// later. An answer now could promise what is not stored any more.
					log.Printf("Some requests were cut off: %v", errors.Join(drainErr, server.Close()))
				}
			})
		}
		wg.Wait()
	}
	defer drain()

	if s.cfg.ClickHouseURL != "" {
		return s.develop(ctx, served, drain)
	}

	dir, err := instance.Open(s.cfg.DataDir)
	if err != nil {
		return fmt.Errorf("%w: %w", errRefused, err)
	}
	defer func() { err = errors.Join(err, dir.Close()) }()

	err = removeLeftovers(dir)
	if err != nil {
		return err
	}
	session, err := s.newSession(ctx, dir)
	if err != nil {
		return err
	}
	decision, err := session.Enter(ctx)
	if err != nil || ctx.Err() != nil {
		session.Release(ctx)
		return ignoreStop(ctx, err)
	}
	if decision.Action == instance.Refuse {
		return fmt.Errorf("%w: %s", errRefused, decision.Reason)
	}
	log.Printf("Start-up: %s", decision.Reason)
	// Last to go: a successor may start as soon as the lease is released.
	defer session.Release(ctx)
	return s.live(ctx, dir, session, decision, served, drain)
}

// listen serves everything on one port, and on another only what may face the internet.
func (s *supervisor) listen(ctx context.Context) ([]*http.Server, <-chan error, error) {
	ports := []int{s.cfg.Port}
	handlers := []http.Handler{s.front}
	if s.cfg.EventsPort != 0 {
		ports = append(ports, s.cfg.EventsPort)
		handlers = append(handlers, app.PublicOnly(s.front))
	}
	var lc net.ListenConfig
	listeners := make([]net.Listener, 0, len(ports))
	for _, port := range ports {
		listener, err := lc.Listen(ctx, "tcp", net.JoinHostPort(s.cfg.Host, strconv.Itoa(port)))
		if err != nil {
			for _, open := range listeners {
				err = errors.Join(err, open.Close())
			}
			return nil, nil, fmt.Errorf("listen: %w", err)
		}
		listeners = append(listeners, listener)
	}
	served := make(chan error, len(ports))
	servers := make([]*http.Server, 0, len(ports))
	for i, listener := range listeners {
		server := app.NewServer(handlers[i])
		servers = append(servers, server)
		go func() { served <- server.Serve(listener) }()
	}
	log.Printf("WireLog %s listening on port %d", version, s.cfg.Port)
	if s.cfg.EventsPort != 0 {
		log.Printf("Port %d takes events only, and may face the internet", s.cfg.EventsPort)
	}
	return servers, served, nil
}

func (s *supervisor) newSession(ctx context.Context, dir *instance.Dir) (*backup.Session, error) {
	if s.cfg.Bucket == nil {
		return backup.NewSession(nil, dir, testTiming()), nil
	}
	bucket, err := backup.NewBucket(s.cfg.Bucket)
	if err != nil {
		return nil, fmt.Errorf("bucket: %w", err)
	}
	if problem := bucket.PlainText(ctx); problem != "" {
		log.Printf("WARNING: %s", problem)
	}
	return backup.NewSession(bucket, dir, testTiming()), nil
}

// live brings the disk to a usable state, serves, and stops in order.
func (s *supervisor) live(ctx context.Context, dir *instance.Dir, session *backup.Session, decision instance.Decision, served <-chan error, drain func()) (err error) {
	connected := decision.Action == instance.Start || decision.Action == instance.Claim ||
		s.cfg.Bucket != nil && (decision.Action == instance.Fresh || decision.Action == instance.Restore)
	work, cancelWork := context.WithCancelCause(ctx)
	defer cancelWork(nil)
	writes := gate.New()
	manager := backup.NewManager(&backup.Options{
		Session: session, Dir: dir, Gate: writes,
		Redactor: s.redactor, Failpoint: s.failpoint, Version: version,
		Interval: s.cfg.BackupInterval, Retain: s.cfg.BackupRetain,
		Connected: connected, Immediately: decision.Action == instance.Restore,
	})
	// From here to the end of the process, whoever finds the lease lost.
	go func() {
		leaseErr := manager.KeepLease(work)
		if leaseErr != nil {
			cancelWork(leaseErr)
		}
	}()
	if problem := outage(decision); problem != "" {
		log.Printf("WARNING: %s", problem)
		manager.ReportOutage(problem)
	}
	if s.cfg.Bucket == nil {
		log.Print("WARNING: backups are off. Set WIRELOG_BUCKET_URL, WIRELOG_BUCKET_KEY_ID and WIRELOG_BUCKET_SECRET to turn them on")
	}

	manifest, err := s.prepareDisk(work, dir, session, decision)
	if err != nil {
		return ignoreStop(ctx, preferCause(work, err))
	}
	clickHouse, err := s.startClickHouse(work, dir, cancelWork)
	if err != nil {
		return ignoreStop(ctx, preferCause(work, err))
	}
	// Every request, insert and backup has ended by then.
	defer func() { err = errors.Join(err, stopClickHouse(ctx, clickHouse)) }()
	err = s.fillDisk(work, dir, session, manifest, clickHouse.MainDSN())
	if err != nil {
		return ignoreStop(ctx, preferCause(work, err))
	}
	return s.serve(work, ctx, &parts{
		dir: dir, manager: manager, served: served, drain: drain, stop: cancelWork,
		app: &app.Options{
			Gate: writes, Backups: manager, Config: s.cfg, ClickHouseDSN: clickHouse.MainDSN(), QueryDSN: clickHouse.QueryDSN(),
			IngestReady: instance.NewSpace(s.cfg.DataDir).Check,
		},
	})
}

// develop serves with somebody else's ClickHouse: no instance, no backups.
func (s *supervisor) develop(ctx context.Context, served <-chan error, drain func()) error {
	log.Print("WARNING: CLICKHOUSE_URL is set, so WireLog makes no backups, does not watch the disk's free space, " +
		"and runs queries with that user's rights")
	err := os.MkdirAll(s.cfg.DataDir, 0o700)
	if err != nil {
		return fmt.Errorf("data directory: %w", err)
	}
	work, cancelWork := context.WithCancelCause(ctx)
	defer cancelWork(nil)
	return s.serve(work, ctx, &parts{
		manager: backup.NewManager(&backup.Options{Session: backup.NewSession(nil, nil, testTiming())}),
		served:  served, drain: drain, stop: cancelWork,
		app: &app.Options{Config: s.cfg, ClickHouseDSN: s.cfg.ClickHouseURL},
	})
}

func outage(decision instance.Decision) string {
	if decision.Action != instance.StartUnprotected {
		return ""
	}
	return decision.Reason
}

// prepareDisk gives the disk its identity before any database starts on it.
func (s *supervisor) prepareDisk(ctx context.Context, dir *instance.Dir, session *backup.Session, decision instance.Decision) (*backup.Manifest, error) {
	var err error
	switch decision.Action {
	case instance.Restore:
		s.front.phase.Store(phaseRestoring)
		var manifest *backup.Manifest
		manifest, err = session.Newest(ctx)
		if err != nil {
			return nil, fmt.Errorf("restore: %w", err)
		}
		err = dir.BeginRestore(manifest.ID)
		if err != nil {
			return nil, fmt.Errorf("restore: %w", err)
		}
		return manifest, nil
	case instance.Fresh:
		var id string
		id, err = session.InstanceID(ctx)
		if err != nil {
			return nil, fmt.Errorf("new instance: %w", err)
		}
		if id == "" {
			id = uuid.NewString()
		}
		// The bucket first: a crash in between leaves an empty disk, which
		// starts over and claims again.
		if s.cfg.Bucket != nil {
			err = session.Claim(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("new instance: %w", err)
			}
		}
		err = dir.Create(id)
	case instance.Claim:
		err = session.Claim(ctx, dir.View().InstanceID)
	case instance.Start, instance.StartUnprotected, instance.Refuse:
	}
	if err != nil {
		return nil, fmt.Errorf("prepare the data directory: %w", err)
	}
	return nil, nil //nolint:nilnil // nothing to restore
}

func (s *supervisor) fillDisk(ctx context.Context, dir *instance.Dir, session *backup.Session, manifest *backup.Manifest, dsn string) error {
	if dir.Initialized() {
		err := checkDisk(ctx, dir, dsn)
		if err != nil {
			return err
		}
	}
	if manifest != nil {
		ch, err := db.ConnectClickHouse(ctx, dsn)
		if err != nil {
			return fmt.Errorf("restore: %w", err)
		}
		err = errors.Join(session.Restore(ctx, manifest, ch, restoredSchema{}, s.failpoint), ch.Close())
		if err != nil {
			return fmt.Errorf("restore: %w", err)
		}
	}
	err := dir.PrepareTemp()
	if err != nil {
		return fmt.Errorf("prepare the data directory: %w", err)
	}
	return nil
}

type parts struct {
	app *app.Options
	// dir is nil in development.
	dir     *instance.Dir
	manager *backup.Manager
	served  <-chan error
	drain   func()
	stop    context.CancelCauseFunc
}

func (s *supervisor) serve(work, signals context.Context, p *parts) error {
	wirelog, err := app.New(work, p.app)
	if err != nil {
		return ignoreStop(signals, preferCause(work, err))
	}
	if p.dir != nil {
		err = p.dir.MarkInitialized()
		if err != nil {
			return errors.Join(fmt.Errorf("record the first start: %w", err), closeApp(signals, wirelog))
		}
	}

	managed := make(chan error, 1)
	go func() {
		managed <- p.manager.Run(work, &backup.Source{
			DB: wirelog.DB, CH: wirelog.CH, Flush: wirelog.Buffer.Flush, Erasures: wirelog.Erasures,
		})
	}()
	handler := withTestAPI(work, wirelog, p.app.Gate)
	s.front.app.Store(&handler)
	s.front.phase.Store(phaseReady)
	log.Print("Ready")

	var cause error
	managerDone := false
	select {
	case <-work.Done():
		cause = stopCause(work, signals)
	case cause = <-managed:
		managerDone = true
	case cause = <-p.served:
		cause = fmt.Errorf("HTTP server: %w", cause)
	}
	if cause != nil {
		log.Printf("Stopping because of a failure: %v", cause)
	} else {
		log.Print("Stopping")
	}
	s.front.phase.Store(phaseStopping)
	p.stop(cause)
	p.drain()
	// A backup that still ran uses the databases that closing the app closes.
	if !managerDone {
		select {
		case managerErr := <-managed:
			cause = errors.Join(cause, managerErr)
		case <-time.After(backupTimeout):
			cause = errors.Join(cause, errBackupStuck)
		}
	}
	return errors.Join(cause, closeApp(signals, wirelog))
}

// closeApp stores buffered events and closes the databases.
func closeApp(ctx context.Context, wirelog *app.App) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- wirelog.Close(ctx) }()
	var err error
	select {
	case err = <-closed:
	case <-ctx.Done():
		err = errCloseStuck
	}
	if err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

// stopCause is nil when the operator asked for the stop.
func stopCause(work, signals context.Context) error {
	if signals.Err() != nil {
		return nil //nolint:nilerr // a requested stop is not a failure
	}
	return fmt.Errorf("stopped: %w", context.Cause(work))
}

// preferCause reports why the work was cancelled instead of the error that
// cancelling it produced.
func preferCause(work context.Context, err error) error {
	cause := context.Cause(work)
	if cause != nil && !errors.Is(cause, context.Canceled) {
		return fmt.Errorf("stopped: %w", cause)
	}
	return err
}

// ignoreStop hides errors that are only the echo of a requested stop.
func ignoreStop(signals context.Context, err error) error {
	if signals.Err() != nil {
		return nil //nolint:nilerr // a requested stop is not a failure
	}
	return err
}

func (s *supervisor) startClickHouse(ctx context.Context, dir *instance.Dir, fail context.CancelCauseFunc) (*chserver.Server, error) {
	cfg := &chserver.Config{DataDir: dir.ClickHousePath(), MemoryMB: s.cfg.ClickHouseMemoryMB, Redactor: s.redactor, Existing: dir.Initialized()}
	if b := s.cfg.Bucket; b != nil {
		cfg.Bucket = &chserver.Bucket{URL: b.URL, Region: b.Region, KeyID: b.KeyID, KeySecret: b.KeySecret}
	}
	server, err := chserver.Start(ctx, cfg)
	if errors.Is(err, chserver.ErrNoDatabase) {
		return nil, damaged(err)
	}
	if err != nil {
		return nil, fmt.Errorf("start the database: %w", err)
	}
	go func() {
		<-server.Done()
		exitErr := server.Err()
		if exitErr != nil {
			fail(exitErr)
		}
	}()
	return server, nil
}

func stopClickHouse(ctx context.Context, server *chserver.Server) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopCHTimeout)
	defer cancel()
	err := server.Stop(ctx)
	if err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	return nil
}
