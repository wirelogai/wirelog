// Package retention deletes events that are older than their project keeps them.
package retention

import (
	"context"
	"log"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/gate"
	"wirelog/internal/policy"
	"wirelog/internal/service"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Worker sweeps expired events and unfinished erasures.
type Worker struct {
	Projects *service.ProjectService
	Policies *policy.Cache
	Erasures *service.ErasureService
	CH       driver.Conn
	Gate     *gate.Gate
}

// Run sweeps at once and then hourly until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		w.Sweep(ctx)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// Sweep runs one pass over every project.
func (w *Worker) Sweep(ctx context.Context) {
	err := w.Erasures.RetryPending(ctx)
	if err != nil {
		log.Printf("Retention: retry pending erasures: %v", db.LogText(err))
	}

	err = w.Erasures.PruneExports(ctx)
	if err != nil {
		log.Printf("Retention: %v", db.LogText(err))
	}

	projects, err := w.Projects.List(ctx)
	if err != nil {
		log.Printf("Retention: list projects: %v", err)
		return
	}
	for i := range projects {
		id := projects[i].ID
		pol, policyErr := w.Policies.ForProject(ctx, id)
		if policyErr != nil {
			log.Printf("Retention: policy for project %s: %v", id, policyErr)
			continue
		}
		if pol.RetentionDays <= 0 {
			continue
		}
		deleteErr := w.expire(ctx, id, pol.RetentionDays)
		if deleteErr != nil {
			log.Printf("Retention: project %s: %v", id, db.LogText(deleteErr))
		}
	}
}

func (w *Worker) expire(ctx context.Context, projectID string, days int) error {
	leave, err := w.Gate.Delete(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the gate says what it waited for
	}
	defer leave()
	return service.DeleteExpiredEvents(ctx, w.CH, projectID, days) //nolint:wrapcheck // the service adds the operation
}
