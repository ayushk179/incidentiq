// Package worker runs the asynchronous investigation engine: a fixed pool of
// goroutines that claim incidents from Postgres, process them under a lease,
// and settle the outcome with fenced writes; plus a reaper that recovers jobs
// whose worker died. Design and reasoning: docs/job-queue.md.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

const (
	// LeaseMargin is added to the job timeout to get the lease duration.
	// Because a job is cancelled at JobTimeout, a live worker always settles
	// (or gives up) before its lease expires, so no heartbeat is needed.
	LeaseMargin = time.Minute

	// settleTimeout bounds the Complete/Fail write after a job ends.
	settleTimeout = 10 * time.Second

	backoffBase = 10 * time.Second
	backoffMax  = 5 * time.Minute
)

// JobStore is the persistence the pool needs. It is declared here, by its
// consumer, not in the repository package: tests fake it in a few lines.
// *repository.PostgresIncidentRepo satisfies it.
type JobStore interface {
	// Claim returns one runnable incident under a new lease, or repository.ErrNoWork.
	Claim(ctx context.Context, owner string, lease time.Duration) (*model.Incident, error)
	// Complete and Fail are fenced by the lease token and return
	// repository.ErrLeaseLost when it is no longer current.
	Complete(ctx context.Context, id, leaseToken uuid.UUID, rep *model.InvestigationReport) error
	Fail(ctx context.Context, id, leaseToken uuid.UUID, errMsg string, maxAttempts int, backoff time.Duration) (model.Status, error)
	// Release hands a job back at shutdown without counting the attempt.
	Release(ctx context.Context, id, leaseToken uuid.UUID) error
}

// Processor does the actual investigation for one claimed incident.
// ctx is cancelled at the job timeout or when the shutdown grace runs out.
type Processor interface {
	Process(ctx context.Context, inc *model.Incident) (*model.InvestigationReport, error)
}

// Config controls the pool's behaviour.
type Config struct {
	Concurrency   int           // number of worker goroutines
	PollInterval  time.Duration // wait after finding no work (jittered ±25%)
	JobTimeout    time.Duration // hard limit per attempt; lease = JobTimeout + LeaseMargin
	MaxAttempts   int           // attempts before an incident becomes FAILED
	ShutdownGrace time.Duration // how long in-flight jobs may run after shutdown starts
	Owner         string        // written to lease_owner, identifies this process
	Observer      Observer      // optional: metrics
}

// Observer is told how each attempt ended. Outcomes: completed, retry,
// failed, abandoned (shutdown), lease_lost, settle_error.
type Observer interface {
	InvestigationSettled(outcome string, d time.Duration)
}

type noObserver struct{}

func (noObserver) InvestigationSettled(string, time.Duration) {}

// Pool runs Config.Concurrency independent claim-process loops.
//
// Each worker claims only when it is idle. There is deliberately no
// dispatcher goroutine feeding a channel: a dispatcher could claim more jobs
// than workers can start, and those jobs would sit in the buffer while their
// leases expire. Independent loops give backpressure for free.
type Pool struct {
	store     JobStore
	processor Processor
	cfg       Config
	lease     time.Duration
	logger    *slog.Logger
}

func NewPool(store JobStore, p Processor, cfg Config, logger *slog.Logger) *Pool {
	if cfg.Observer == nil {
		cfg.Observer = noObserver{}
	}
	return &Pool{
		store:     store,
		processor: p,
		cfg:       cfg,
		lease:     cfg.JobTimeout + LeaseMargin,
		logger:    logger.With("component", "worker"),
	}
}

// Run starts the workers and blocks until all of them have exited.
//
// Shutdown is two-stage:
//  1. When ctx is cancelled, workers stop claiming new incidents.
//  2. In-flight jobs keep running on a separate context, which is cancelled
//     ShutdownGrace later. A job abandoned that way is not lost: its lease
//     expires and the reaper makes it PENDING again.
func (p *Pool) Run(ctx context.Context) {
	// jobCtx keeps ctx's values but not its cancellation (WithoutCancel), so
	// stopping claims does not instantly kill a half-done investigation.
	// enforceGrace cancels it ShutdownGrace after ctx is done.
	jobCtx, cancelJobs := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelJobs()

	workersDone := make(chan struct{})
	go p.enforceGrace(ctx, workersDone, cancelJobs)

	p.logger.Info("worker pool started",
		"concurrency", p.cfg.Concurrency, "owner", p.cfg.Owner,
		"job_timeout", p.cfg.JobTimeout.String(), "lease", p.lease.String())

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
			"grace", p.cfg.ShutdownGrace.String())
		cancelJobs()
	case <-workersDone:
	}
}

// loop is one worker: claim, process, repeat; wait a jittered interval when
// there is no work or the claim failed.
func (p *Pool) loop(ctx, jobCtx context.Context, id int) {
	log := p.logger.With("worker_id", id)

	for ctx.Err() == nil {
		inc, err := p.store.Claim(ctx, p.cfg.Owner, p.lease)
		switch {
		case err == nil:
			p.process(jobCtx, log, inc)
			continue // there may be more work: claim again immediately
		case errors.Is(err, repository.ErrNoWork):
			// Normal idle case; fall through to the wait.
		case ctx.Err() != nil:
			// The claim failed because we are shutting down. If it had
			// actually committed, the lease expires and the reaper requeues it.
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

// process runs one attempt and settles its outcome:
//
//	success              -> Complete (fenced; report saved in the same tx)
//	shutdown grace hit   -> Release (fenced; runnable at once, attempt not counted)
//	any other error      -> Fail (fenced; retry with backoff, or FAILED)
//	ErrLeaseLost on write-> nothing: someone else owns the job now
func (p *Pool) process(jobCtx context.Context, log *slog.Logger, inc *model.Incident) {
	log = log.With("incident_id", inc.ID, "attempt", inc.AttemptCount)
	if inc.LeaseToken == nil {
		// Claim always sets a token; this guards against a broken store.
		log.Error("claimed incident has no lease token; skipping")
		return
	}
	token := *inc.LeaseToken

	start := time.Now()
	rep, err := p.runAttempt(jobCtx, inc)
	elapsed := time.Since(start)
	log = log.With("duration_ms", elapsed.Milliseconds())

	observe := func(outcome string) { p.cfg.Observer.InvestigationSettled(outcome, elapsed) }

	// Settle with a fresh context: the attempt's context may already be
	// cancelled (that may be why it failed), and recording the outcome must
	// not depend on it. WithoutCancel keeps values (e.g. trace IDs).
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(jobCtx), settleTimeout)
	defer cancel()

	if err != nil && jobCtx.Err() != nil {
		// Cancelled by shutdown, not by the job timeout. Shutdown is not the
		// job's fault: hand it back for another replica (or this one after
		// restart) to run now, rather than leaving it until the lease
		// expires. If the release fails (database down), the lease still
		// expires and the reaper requeues it, so nothing is lost.
		observe("abandoned")
		if rerr := p.store.Release(settleCtx, inc.ID, token); rerr != nil && !errors.Is(rerr, repository.ErrLeaseLost) {
			log.Warn("investigation abandoned at shutdown; release failed, the reaper will requeue it", "error", rerr)
			return
		}
		log.Warn("investigation abandoned at shutdown and released")
		return
	}

	if err == nil {
		rep.DurationMS = int(elapsed.Milliseconds())
		switch err := p.store.Complete(settleCtx, inc.ID, token, rep); {
		case errors.Is(err, repository.ErrLeaseLost):
			observe("lease_lost")
			log.Warn("investigation finished but lease was lost; result discarded")
		case err != nil:
			// The lease will expire and the job will be retried.
			observe("settle_error")
			log.Error("saving investigation result failed", "error", err)
		default:
			observe("completed")
			log.Info("investigation completed", "verdict", rep.Verdict)
		}
		return
	}

	backoff := retryBackoff(inc.AttemptCount)
	maxAttempts := p.cfg.MaxAttempts
	if permanent(err) {
		maxAttempts = 0 // attempt_count >= 0 always holds: FAILED now
	}
	status, ferr := p.store.Fail(settleCtx, inc.ID, token, err.Error(), maxAttempts, backoff)
	switch {
	case errors.Is(ferr, repository.ErrLeaseLost):
		observe("lease_lost")
		log.Warn("investigation failed and lease was lost", "error", err)
	case ferr != nil:
		observe("settle_error")
		log.Error("recording failure failed", "error", err, "record_error", ferr)
	case status == model.StatusFailed && maxAttempts == 0:
		observe("failed")
		log.Error("investigation failed with a non-retryable error", "error", err)
	case status == model.StatusFailed:
		observe("failed")
		log.Error("investigation failed permanently", "error", err, "max_attempts", p.cfg.MaxAttempts)
	default:
		observe("retry")
		log.Warn("investigation failed; will retry", "error", err, "retry_in", backoff.String())
	}
}

// permanent reports whether err says that retrying cannot help (a bad API
// key, an exhausted daily quota). Any error in the chain with a method
// Permanent() bool that returns true counts. The worker defines only the
// method it needs and imports nothing from the packages that produce such
// errors: in Go, a type satisfies an interface just by having its methods.
func permanent(err error) bool {
	var p interface{ Permanent() bool }
	return errors.As(err, &p) && p.Permanent()
}

// runAttempt calls the processor under the job timeout. A panic is turned
// into an error: an unrecovered panic in any goroutine kills the process.
func (p *Pool) runAttempt(jobCtx context.Context, inc *model.Incident) (rep *model.InvestigationReport, err error) {
	ctx, cancel := context.WithTimeout(jobCtx, p.cfg.JobTimeout)
	defer cancel()

	defer func() {
		if r := recover(); r != nil {
			rep, err = nil, fmt.Errorf("processor panic: %v", r)
		}
	}()

	rep, err = p.processor.Process(ctx, inc)
	if err == nil && rep == nil {
		err = errors.New("processor returned no report")
	}
	return rep, err
}

// retryBackoff is exponential in the attempt number, capped:
// attempt 1 -> 10s, 2 -> 20s, 3 -> 40s, ... up to backoffMax.
func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := backoffBase
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= backoffMax {
			return backoffMax
		}
	}
	return d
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
	spread := d / 2 // total width of the ±25% band
	if spread <= 0 {
		return d
	}
	return d - spread/2 + rand.N(spread)
}
