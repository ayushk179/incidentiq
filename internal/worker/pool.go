// Package worker runs the asynchronous investigation engine: a fixed pool of
// goroutines that each claim incidents from Postgres and process them.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

// Claimer takes one runnable incident under a lease, or returns
// repository.ErrNoWork. It is declared here, by its consumer, and not in the
// repository package: the worker needs only this one method, and tests can
// fake it in a few lines. *repository.PostgresIncidentRepo satisfies it.
type Claimer interface {
	Claim(ctx context.Context, owner string, lease time.Duration) (*model.Incident, error)
}

// Processor does the actual investigation for one claimed incident.
// ctx is cancelled if the pool's shutdown grace period runs out.
type Processor interface {
	Process(ctx context.Context, inc *model.Incident) error
}

// Config controls the pool's behaviour.
type Config struct {
	Concurrency   int           // number of worker goroutines
	PollInterval  time.Duration // wait after finding no work (jittered ±25%)
	LeaseDuration time.Duration // lease requested on each claim
	ShutdownGrace time.Duration // how long in-flight jobs may run after shutdown starts
	Owner         string        // written to lease_owner, identifies this process
}

// Pool runs Config.Concurrency independent claim-process loops.
//
// Each worker claims only when it is idle. There is deliberately no
// dispatcher goroutine feeding a channel: a dispatcher could claim more jobs
// than workers can start, and those jobs would sit in the buffer while their
// leases expire. Independent loops give backpressure for free.
type Pool struct {
	claimer   Claimer
	processor Processor
	cfg       Config
	logger    *slog.Logger
}

func NewPool(c Claimer, p Processor, cfg Config, logger *slog.Logger) *Pool {
	return &Pool{claimer: c, processor: p, cfg: cfg, logger: logger.With("component", "worker")}
}

// Run starts the workers and blocks until all of them have exited.
//
// Shutdown is two-stage:
//  1. When ctx is cancelled, workers stop claiming new incidents.
//  2. In-flight jobs keep running on a separate context, which is cancelled
//     ShutdownGrace later. A job abandoned that way is not lost: its lease
//     expires and the reaper (next step) makes it PENDING again.
func (p *Pool) Run(ctx context.Context) {
	// jobCtx keeps ctx's values but not its cancellation (WithoutCancel), so
	// stopping claims does not instantly kill a half-done investigation.
	// enforceGrace cancels it ShutdownGrace after ctx is done.
	jobCtx, cancelJobs := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelJobs()

	workersDone := make(chan struct{})
	go p.enforceGrace(ctx, workersDone, cancelJobs)

	p.logger.Info("worker pool started",
		"concurrency", p.cfg.Concurrency, "owner", p.cfg.Owner)

	var wg sync.WaitGroup
	for i := range p.cfg.Concurrency {
		wg.Go(func() { p.loop(ctx, jobCtx, i) })
	}
	wg.Wait()
	close(workersDone)

	p.logger.Info("worker pool stopped")
}

// enforceGrace waits for shutdown to begin, then gives in-flight jobs
// ShutdownGrace to finish before cancelling their context. It returns early
// as soon as all workers are done, so it never outlives Run for long.
func (p *Pool) enforceGrace(ctx context.Context, workersDone <-chan struct{}, cancelJobs context.CancelFunc) {
	select {
	case <-ctx.Done():
	case <-workersDone:
		return
	}

	t := time.NewTimer(p.cfg.ShutdownGrace)
	defer t.Stop()
	select {
	case <-t.C:
		p.logger.Warn("shutdown grace expired, cancelling in-flight investigations",
			"grace", p.cfg.ShutdownGrace)
		cancelJobs()
	case <-workersDone:
	}
}

// loop is one worker: claim, process, repeat; wait a jittered interval when
// there is no work or the claim failed.
func (p *Pool) loop(ctx, jobCtx context.Context, id int) {
	log := p.logger.With("worker_id", id)

	for ctx.Err() == nil {
		inc, err := p.claimer.Claim(ctx, p.cfg.Owner, p.cfg.LeaseDuration)
		switch {
		case err == nil:
			p.process(jobCtx, log, inc)
			continue // there may be more work: claim again immediately
		case errors.Is(err, repository.ErrNoWork):
			// Normal idle case; fall through to the wait.
		case ctx.Err() != nil:
			// The claim failed because we are shutting down. If it had
			// actually committed, the row's lease will expire and the
			// reaper will requeue it.
			return
		default:
			// Postgres unavailable, etc. Do not crash; back off and retry.
			log.Error("claim failed", "error", err)
		}

		if !sleep(ctx, jitter(p.cfg.PollInterval)) {
			return
		}
	}
}

// process runs the processor for one incident. A panic inside the processor
// is recovered and logged so that one bad incident cannot kill the whole
// process: an unrecovered panic in any goroutine terminates the program.
func (p *Pool) process(ctx context.Context, log *slog.Logger, inc *model.Incident) {
	log = log.With("incident_id", inc.ID, "attempt", inc.AttemptCount)
	start := time.Now()

	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("processor panic: %v", r)
			}
		}()
		return p.processor.Process(ctx, inc)
	}()

	if err != nil {
		// Recording the failure on the row needs fenced completion (next
		// step). Until then the lease expiry handles it.
		log.Error("investigation failed", "error", err, "duration_ms", time.Since(start).Milliseconds())
		return
	}
	log.Info("investigation finished", "duration_ms", time.Since(start).Milliseconds())
}

// sleep waits for d or until ctx is done. It reports whether the full
// duration elapsed (false means: stop, we are shutting down).
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// jitter spreads d by ±25% so that N idle workers (and N replicas) do not
// poll Postgres in lockstep.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	spread := d / 2 // total width of the ±25% band
	if spread <= 0 {
		return d
	}
	return d - spread/2 + rand.N(spread)
}

// LogProcessor is a placeholder Processor for this step: it only logs.
// It is replaced by the real investigation pipeline later in Phase 3.
type LogProcessor struct {
	Logger *slog.Logger
}

func (lp LogProcessor) Process(_ context.Context, inc *model.Incident) error {
	lp.Logger.Info("processing incident (stub)",
		"incident_id", inc.ID, "services", inc.Services,
		"window_start", inc.WindowStart, "window_end", inc.WindowEnd)
	return nil
}
