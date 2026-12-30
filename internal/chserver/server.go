// Package chserver runs a private ClickHouse server as a child process.
//
// The server listens on loopback only, with random passwords that change on
// every start. If it exits on its own the caller is told and is expected to
// exit too: there is no restart loop here.
package chserver

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"wirelog/internal/secret"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	defaultBinary       = "clickhouse"
	defaultStartTimeout = 2 * time.Minute
	readyPollInterval   = 100 * time.Millisecond
	readyPingTimeout    = 2 * time.Second
	minMemoryMB         = 512
	maxLogLine          = 1 << 20
	preprocessedDir     = "preprocessed_configs"
)

// ErrExited reports that ClickHouse stopped without being asked to.
var ErrExited = errors.New("ClickHouse exited unexpectedly")

var (
	// ErrNoDatabase means a data directory that should hold WireLog's database
	// does not.
	ErrNoDatabase = errors.New("ClickHouse holds no WireLog database")

	errStartTimeout = errors.New("ClickHouse did not become ready in time")
	errMemoryTooLow = fmt.Errorf("ClickHouse needs a memory limit of at least %d MB", minMemoryMB)
	errNotLoopback  = errors.New("no loopback TCP address")
)

// Config describes the server to run.
type Config struct {
	// Bucket is nil when backups are not configured.
	Bucket *Bucket
	// Redactor cleans the server's own log output.
	Redactor *secret.Redactor
	// Binary defaults to "clickhouse" on the PATH.
	Binary string
	// DataDir holds ClickHouse's data. It is created when missing.
	DataDir string
	// MemoryMB is an absolute cap, never derived from the host.
	MemoryMB int
	// Existing says the data directory was used before, so that a missing
	// database is an error and not a new instance.
	Existing bool
	// StartTimeout covers loading all parts from a cold disk.
	StartTimeout time.Duration
}

// Server is a running ClickHouse child process.
type Server struct {
	exitErr  error
	cmd      *exec.Cmd
	done     chan struct{}
	stopping chan struct{}
	runDir   string
	mainDSN  string
	queryDSN string
	stopOnce sync.Once
}

// Start writes a fresh config, starts ClickHouse and waits until it answers and
// the WireLog database exists.
func Start(ctx context.Context, cfg *Config) (*Server, error) {
	if cfg.MemoryMB < minMemoryMB {
		return nil, errMemoryTooLow
	}
	err := RemoveLeftovers(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	runDir, err := runtimeDir(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	err = os.Mkdir(runDir, privateDir)
	if err != nil {
		return nil, fmt.Errorf("create ClickHouse runtime directory: %w", err)
	}
	s, err := launch(ctx, cfg, runDir)
	if err != nil {
		removeAll(runDir)
		return nil, err
	}
	timeout := cfg.StartTimeout
	if timeout <= 0 {
		timeout = defaultStartTimeout
	}
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = s.waitReady(readyCtx, cfg.Existing)
	if err != nil {
		s.Kill()
		return nil, err
	}
	return s, nil
}

// runtimeDir holds the config with the bucket's secret, outside the data
// directory. Its name follows from the data directory, which one process owns at
// a time, so that the next start finds what a killed one left behind.
func runtimeDir(dataDir string) (string, error) {
	full, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("find the data directory: %w", err)
	}
	return filepath.Join(os.TempDir(), "wirelog-clickhouse-"+hexHash(full)[:16]), nil
}

// RemoveLeftovers deletes the config of a server that was killed. The caller
// owns the data directory.
func RemoveLeftovers(dataDir string) error {
	runDir, err := runtimeDir(dataDir)
	if err != nil {
		return err
	}
	err = os.RemoveAll(runDir)
	if err != nil {
		return fmt.Errorf("remove an old ClickHouse config: %w", err)
	}
	return nil
}

func launch(ctx context.Context, cfg *Config, runDir string) (*Server, error) {
	err := prepareDataDir(cfg.DataDir, runDir)
	if err != nil {
		return nil, err
	}
	port, err := freePort(ctx)
	if err != nil {
		return nil, err
	}
	mainPassword, queryPassword := rand.Text(), rand.Text()
	configPath, err := writeConfig(runDir, cfg, port, mainPassword, queryPassword)
	if err != nil {
		return nil, err
	}

	binary := cfg.Binary
	if binary == "" {
		binary = defaultBinary
	}
	// The child outlives the start context on purpose: Stop ends it.
	cmd := exec.Command(binary, "server", "--config-file="+configPath) //nolint:gosec,noctx // fixed arguments; lifetime is managed by Stop
	cmd.Dir = cfg.DataDir
	// A clean environment: ours holds the admin password and bucket secret.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + runDir, "TZ=UTC", "LANG=C.UTF-8",
		"CLICKHOUSE_WATCHDOG_ENABLE=0",
		// Give freed memory back at once. ClickHouse compares its limit with what
		// the allocator holds, which by default includes seconds of freed memory.
		// Cap per-thread caches at 4 KiB (default 32 KiB) so idle and active
		// threads do not hoard multi-page slabs across dozens of threads, and
		// use few arenas so small pieces do not fragment across every core.
		"MALLOC_CONF=" + mallocConf(cfg.MemoryMB),
	}
	// Its own process group, so a terminal's Ctrl-C reaches only the supervisor.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logReader, logWriter := io.Pipe()
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter

	// ClickHouse may soon remove what the server before it had replaced.
	err = syncDir(cfg.DataDir, syncFilesystem)
	if err != nil {
		return nil, err
	}
	err = cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("start ClickHouse: %w", err)
	}
	s := &Server{
		cmd: cmd, runDir: runDir, done: make(chan struct{}), stopping: make(chan struct{}),
		mainDSN: dsn(mainUser, mainPassword, port), queryDSN: dsn(queryUser, queryPassword, port),
	}
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		relayLogs(logReader, cfg.Redactor)
	}()
	go s.watch(logWriter, logDone)
	go syncDisk(cfg.DataDir, s.done, syncFilesystem)
	return s, nil
}

// prepareDataDir also points ClickHouse's merged copy of its config, which
// contains the bucket secret, at the private runtime directory, not the volume.
func prepareDataDir(dataDir, runDir string) error {
	err := os.MkdirAll(dataDir, privateDir)
	if err != nil {
		return fmt.Errorf("create ClickHouse data directory: %w", err)
	}
	link := filepath.Join(dataDir, preprocessedDir)
	err = os.RemoveAll(link)
	if err != nil {
		return fmt.Errorf("remove old ClickHouse config copy: %w", err)
	}
	target := filepath.Join(runDir, preprocessedDir)
	err = os.Mkdir(target, privateDir)
	if err != nil {
		return fmt.Errorf("create ClickHouse config copy directory: %w", err)
	}
	err = os.Symlink(target, link)
	if err != nil {
		return fmt.Errorf("link ClickHouse config copy: %w", err)
	}
	return nil
}

func freePort(ctx context.Context) (int, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find a free port: %w", err)
	}
	addr, ok := l.Addr().(*net.TCPAddr)
	closeErr := l.Close()
	if closeErr != nil {
		return 0, fmt.Errorf("release probed port: %w", closeErr)
	}
	if !ok {
		return 0, errNotLoopback
	}
	return addr.Port, nil
}

func relayLogs(r io.Reader, redactor *secret.Redactor) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, maxLogLine)
	for scanner.Scan() {
		log.Printf("clickhouse: %s", redactor.String(scanner.Text()))
	}
	// A line over the limit stops the scanner; keep draining so the child
	// never blocks on a full pipe.
	_, err := io.Copy(io.Discard, r)
	if err != nil {
		log.Printf("clickhouse log relay: %v", err)
	}
}

// MainDSN connects with full rights to the WireLog database. It contains a
// password: do not log it.
func (s *Server) MainDSN() string { return s.mainDSN }

func describeExit(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// QueryDSN connects as a user that can only read the WireLog database. It
// contains a password: do not log it.
func (s *Server) QueryDSN() string { return s.queryDSN }

// Done is closed once the process has exited.
func (s *Server) Done() <-chan struct{} { return s.done }

// Err returns ErrExited after an exit nobody asked for, and nil otherwise. It
// is valid once Done is closed.
func (s *Server) Err() error {
	select {
	case <-s.done:
		return s.exitErr
	default:
		return nil
	}
}

// Stop asks ClickHouse to exit and waits. If ctx ends first the process is
// killed, which ClickHouse survives without losing acknowledged inserts.
func (s *Server) Stop(ctx context.Context) error {
	s.markStopping()
	err := s.cmd.Process.Signal(syscall.SIGTERM)
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.Printf("signal ClickHouse: %v", err)
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		s.Kill()
		return fmt.Errorf("ClickHouse did not stop in time and was killed: %w", ctx.Err())
	}
}

// Kill ends the process at once and waits for it.
func (s *Server) Kill() {
	s.markStopping()
	err := s.cmd.Process.Kill()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.Printf("kill ClickHouse: %v", err)
	}
	<-s.done
}

func (s *Server) watch(logWriter *io.PipeWriter, logDone <-chan struct{}) {
	waitErr := s.cmd.Wait()
	closeErr := logWriter.Close()
	if closeErr != nil {
		log.Printf("clickhouse log relay: %v", closeErr)
	}
	<-logDone
	select {
	case <-s.stopping:
		s.exitErr = nil
	default:
		s.exitErr = fmt.Errorf("%w: %s", ErrExited, describeExit(waitErr))
	}
	removeAll(s.runDir)
	close(s.done)
}

func (s *Server) waitReady(ctx context.Context, existing bool) error {
	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()
	for {
		err := s.openDatabase(ctx, existing)
		if err == nil || errors.Is(err, ErrNoDatabase) {
			return err
		}
		select {
		case <-s.done:
			return s.exitErr
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", errStartTimeout, err)
		case <-ticker.C:
		}
	}
}

// openDatabase connects to the default database, because the WireLog one does
// not exist on a new disk.
func (s *Server) openDatabase(ctx context.Context, existing bool) error {
	conn, err := s.adminConn()
	if err != nil {
		return err
	}
	defer closeConn(conn)
	pingCtx, cancel := context.WithTimeout(ctx, readyPingTimeout)
	defer cancel()
	err = conn.Ping(pingCtx)
	if err != nil {
		return fmt.Errorf("ping ClickHouse: %w", err)
	}
	if existing {
		var found uint8
		err = conn.QueryRow(ctx, "EXISTS DATABASE "+Database).Scan(&found)
		if err != nil {
			return fmt.Errorf("look for the WireLog database: %w", err)
		}
		if found == 0 {
			return ErrNoDatabase
		}
		return nil
	}
	err = conn.Exec(ctx, "CREATE DATABASE IF NOT EXISTS "+Database)
	if err != nil {
		return fmt.Errorf("create the WireLog database: %w", err)
	}
	return nil
}

func (s *Server) adminConn() (driver.Conn, error) {
	opts, err := clickhouse.ParseDSN(s.mainDSN)
	if err != nil {
		return nil, fmt.Errorf("parse ClickHouse DSN: %w", err)
	}
	opts.Auth.Database = "default"
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("open ClickHouse: %w", err)
	}
	return conn, nil
}

func (s *Server) markStopping() {
	s.stopOnce.Do(func() { close(s.stopping) })
}

func closeConn(conn driver.Conn) {
	err := conn.Close()
	if err != nil {
		log.Printf("close ClickHouse connection: %v", err)
	}
}

func removeAll(dir string) {
	err := os.RemoveAll(dir)
	if err != nil {
		log.Printf("remove %s: %v", dir, err)
	}
}

func mallocConf(memoryMB int) string {
	narenas := 4
	if memoryMB <= smallMemoryMB {
		narenas = 2
	}
	return "dirty_decay_ms:0,muzzy_decay_ms:0,percpu_arena:disabled,narenas:" + strconv.Itoa(narenas) + ",tcache_max:4096"
}
