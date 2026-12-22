package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

// These tests run inside synctest bubbles: time is fake and only advances
// when every goroutine in the bubble is blocked. Sleeps and timeouts are
// therefore instant and exact, and synctest.Wait() means "let all workers
// run until they are idle".

// fakeClaimer hands out queued incidents, after first returning any queued errors.
type fakeClaimer struct {
	mu    sync.Mutex
	queue []*model.Incident
	errs  []error
	calls int
}

func (f *fakeClaimer) Claim(_ context.Context, _ string, _ time.Duration) (*model.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return nil, err
	}
	if len(f.queue) == 0 {
		return nil, repository.ErrNoWork
	}
	inc := f.queue[0]
	f.queue = f.queue[1:]
	return inc, nil
}

// processorFunc adapts a plain function to the Processor interface, the same
// trick as http.HandlerFunc.
type processorFunc func(ctx context.Context, inc *model.Incident) error

func (f processorFunc) Process(ctx context.Context, inc *model.Incident) error { return f(ctx, inc) }

func incidents(n int) []*model.Incident {
	out := make([]*model.Incident, n)
	for i := range out {
		out[i] = &model.Incident{ID: uuid.New()}
	}
	return out
}

func testConfig(concurrency int) Config {
	return Config{
		Concurrency:   concurrency,
		PollInterval:  time.Second,
		LeaseDuration: time.Minute,
		ShutdownGrace: 20 * time.Second,
		Owner:         "test",
	}
}

// startPool runs the pool in a goroutine and returns a cancel func and a
// channel closed when Run returns.
func startPool(p *Pool) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	return cancel, done
}

var discard = slog.New(slog.DiscardHandler)

func TestPoolProcessesEachIncidentOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jobs := incidents(10)
		claimer := &fakeClaimer{queue: jobs}

		var mu sync.Mutex
		seen := make(map[uuid.UUID]int)
		proc := processorFunc(func(_ context.Context, inc *model.Incident) error {
			mu.Lock()
			seen[inc.ID]++
			mu.Unlock()
			return nil
		})

		cancel, done := startPool(NewPool(claimer, proc, testConfig(3), discard))
		synctest.Wait() // every worker has drained the queue and is idle

		mu.Lock()
		if len(seen) != len(jobs) {
			t.Errorf("processed %d distinct incidents, want %d", len(seen), len(jobs))
		}
		for id, n := range seen {
			if n != 1 {
				t.Errorf("incident %s processed %d times", id, n)
			}
		}
		mu.Unlock()

		cancel()
		<-done // Run must return promptly when idle workers are told to stop
	})
}

func TestPoolStopsClaimingAfterCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		claimer := &fakeClaimer{}
		cancel, done := startPool(NewPool(claimer, processorFunc(nil), testConfig(2), discard))
		synctest.Wait()

		cancel()
		<-done
		claimer.mu.Lock()
		callsAtStop := claimer.calls
		claimer.mu.Unlock()

		time.Sleep(time.Minute) // fake time: many poll intervals pass instantly
		claimer.mu.Lock()
		defer claimer.mu.Unlock()
		if claimer.calls != callsAtStop {
			t.Errorf("claims after stop: %d, want 0", claimer.calls-callsAtStop)
		}
	})
}

func TestPoolShutdownGrace(t *testing.T) {
	t.Parallel()

	t.Run("in-flight job finishes within grace", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var jobErr error
			proc := processorFunc(func(ctx context.Context, _ *model.Incident) error {
				time.Sleep(5 * time.Second) // a job shorter than the grace period
				jobErr = ctx.Err()
				return jobErr
			})
			cancel, done := startPool(NewPool(&fakeClaimer{queue: incidents(1)}, proc, testConfig(1), discard))
			synctest.Wait() // the job is now sleeping

			start := time.Now()
			cancel()
			<-done
			if elapsed := time.Since(start); elapsed != 5*time.Second {
				t.Errorf("Run returned after %v, want 5s (job's own duration)", elapsed)
			}
			if jobErr != nil {
				t.Errorf("job context err = %v, want nil (not cancelled within grace)", jobErr)
			}
		})
	})

	t.Run("job exceeding grace is cancelled", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var jobErr error
			proc := processorFunc(func(ctx context.Context, _ *model.Incident) error {
				<-ctx.Done() // a job that only stops when told to
				jobErr = ctx.Err()
				return jobErr
			})
			cfg := testConfig(1)
			cancel, done := startPool(NewPool(&fakeClaimer{queue: incidents(1)}, proc, cfg, discard))
			synctest.Wait()

			start := time.Now()
			cancel()
			<-done
			if elapsed := time.Since(start); elapsed != cfg.ShutdownGrace {
				t.Errorf("Run returned after %v, want %v", elapsed, cfg.ShutdownGrace)
			}
			if !errors.Is(jobErr, context.Canceled) {
				t.Errorf("job context err = %v, want context.Canceled", jobErr)
			}
		})
	})
}

func TestPoolSurvivesClaimErrorsAndPanics(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jobs := incidents(2)
		claimer := &fakeClaimer{
			queue: jobs,
			errs:  []error{errors.New("db down"), errors.New("db down")},
		}

		var mu sync.Mutex
		var processed []uuid.UUID
		proc := processorFunc(func(_ context.Context, inc *model.Incident) error {
			if inc.ID == jobs[0].ID {
				panic("bad incident")
			}
			mu.Lock()
			processed = append(processed, inc.ID)
			mu.Unlock()
			return nil
		})

		// One worker: if either the errors or the panic killed it, job 2 would never run.
		cancel, done := startPool(NewPool(claimer, proc, testConfig(1), discard))
		time.Sleep(10 * time.Second) // enough fake time for both error back-offs
		synctest.Wait()

		mu.Lock()
		if len(processed) != 1 || processed[0] != jobs[1].ID {
			t.Errorf("processed = %v, want [%s]", processed, jobs[1].ID)
		}
		mu.Unlock()

		cancel()
		<-done
	})
}

func TestJitterStaysInBand(t *testing.T) {
	t.Parallel()
	d := time.Second
	for range 1000 {
		got := jitter(d)
		if got < 750*time.Millisecond || got >= 1250*time.Millisecond {
			t.Fatalf("jitter(%v) = %v, want within [750ms, 1250ms)", d, got)
		}
	}
}
