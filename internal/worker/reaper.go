package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

// reapBatch bounds each reaper transaction; see ReapExpired.
const reapBatch = 100

// ReapStore is the single method the reaper needs.
type ReapStore interface {
	ReapExpired(ctx context.Context, maxAttempts, limit int) ([]repository.ReapedIncident, error)
}

// Reaper periodically recovers incidents whose worker crashed or stalled:
// IN_PROGRESS rows with an expired lease go back to PENDING, or to FAILED
// once out of attempts. It is safe to run one per replica.
type Reaper struct {
	store       ReapStore
	interval    time.Duration
	maxAttempts int
	logger      *slog.Logger
}

func NewReaper(store ReapStore, interval time.Duration, maxAttempts int, logger *slog.Logger) *Reaper {
	return &Reaper{
		store:       store,
		interval:    interval,
		maxAttempts: maxAttempts,
		logger:      logger.With("component", "reaper"),
	}
}

// Run reaps once immediately (to recover jobs orphaned by a previous crash
// of this process), then every interval, until ctx is cancelled.
func (r *Reaper) Run(ctx context.Context) {
	r.logger.Info("reaper started", "interval", r.interval.String())
	for {
		r.reapAll(ctx)
		if !sleep(ctx, jitter(r.interval)) {
			r.logger.Info("reaper stopped")
			return
		}
	}
}

// reapAll keeps reaping while full batches come back, so a large backlog is
// cleared in one tick, but each transaction stays small.
func (r *Reaper) reapAll(ctx context.Context) {
	for ctx.Err() == nil {
		reaped, err := r.store.ReapExpired(ctx, r.maxAttempts, reapBatch)
		if err != nil {
			if ctx.Err() == nil {
				r.logger.Error("reap failed", "error", err)
			}
			return
		}
		for _, ri := range reaped {
			if ri.Status == model.StatusFailed {
				r.logger.Error("lease expired, out of attempts: incident failed",
					"incident_id", ri.ID, "lost_by", ri.LeaseOwner)
			} else {
				r.logger.Warn("lease expired: incident requeued",
					"incident_id", ri.ID, "lost_by", ri.LeaseOwner)
			}
		}
		if len(reaped) < reapBatch {
			return
		}
	}
}
