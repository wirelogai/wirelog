// Command wirelog runs WireLog: it supervises a private ClickHouse, keeps
// SQLite next to it, and copies both to a bucket.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"wirelog/internal/app"
	"wirelog/internal/config"
	"wirelog/internal/secret"
)

// version is set at build time.
var version = "dev"

var errNotReady = errors.New("not ready")

func main() {
	healthcheck := flag.Bool("healthcheck", false, "Check that the local server is ready, then exit")
	flag.Parse()
	os.Exit(run(*healthcheck))
}

func run(healthcheck bool) int {
	if healthcheck {
		err := checkReady(os.Getenv("PORT"))
		if err != nil {
			log.Printf("healthcheck: %v", err)
			return 1
		}
		return 0
	}
	harden()
	cfg, err := config.Load()
	// From here on every log line passes the redactor, whoever wrote it.
	redactor := secret.NewRedactor(cfg.Secrets()...)
	log.SetOutput(redactor.Writer(os.Stderr))
	if err != nil {
		log.Printf("WireLog cannot start: %v", err)
		return 1
	}
	app.LimitMemory()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = newSupervisor(cfg, redactor).run(ctx)
	if err != nil {
		log.Printf("WireLog stopped: %v", err)
		return 1
	}
	log.Print("WireLog stopped")
	return 0
}

func checkReady(port string) error {
	if port == "" {
		port = "3000"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/readyz") //nolint:noctx,gosec // a one-shot loopback request with a timeout
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s", errNotReady, resp.Status)
	}
	return nil
}
