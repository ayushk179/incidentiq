package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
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

type failCall struct {
	id          uuid.UUID
	errMsg      string
	maxAttempts int
	backoff     time.Duration
}

// fakeStore hands out queued incidents (after any queued claim errors) and
// records how each one was settled.
type fakeStore struct {
	mu        sync.Mutex
	queue     []*model.Incident
	claimErrs []error
	claims    int

	completeErr error // returned by Complete, e.g. ErrLeaseLost
	completed   map[uuid.UUID]*model.InvestigationReport
	failed      []failCall
	released    []uuid.UUID
}

func newFakeStore(jobs ...*model.Incident) *fakeStore {
	return &fakeStore{queue: jobs, completed: make(map[uuid.UUID]*model.InvestigationReport)}
}

func (f *fakeStore) Claim(_ context.Context, _ string, _ time.Duration) (*model.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	if len(f.claimErrs) > 0 {
		err := f.claimErrs[0]
		f.claimErrs = f.claimErrs[1:]
		return nil, err
	}
	if len(f.queue) == 0 {
		return nil, repository.ErrNoWork
	}
	inc := f.queue[0]
	f.queue = f.queue[1:]
	return inc, nil
}

func (f *fakeStore) Complete(ctx context.Context, id, _ uuid.UUID, rep *model.InvestigationReport) error {
	if ctx.Err() != nil {
		return ctx.Err() // settle must never be handed a dead context
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.completeErr != nil {
		return f.completeErr
	}
	f.completed[id] = rep
	return nil
}

func (f *fakeStore) Fail(ctx context.Context, id, _ uuid.UUID, errMsg string, maxAttempts int, backoff time.Duration) (model.Status, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = append(f.failed, failCall{id: id, errMsg: errMsg, maxAttempts: maxAttempts, backoff: backoff})
	return model.StatusPending, nil
}

func (f *fakeStore) Release(ctx context.Context, id, _ uuid.UUID) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
	return nil
}

func (f *fakeStore) releasedIDs() []uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uuid.UUID(nil), f.released...)
}

// snapshot returns copies of the settled outcomes under the lock.
func (f *fakeStore) snapshot() (map[uuid.UUID]*model.InvestigationReport, []failCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := make(map[uuid.UUID]*model.InvestigationReport, len(f.completed))
	for k, v := range f.completed {
		c[k] = v
	}
	return c, append([]failCall(nil), f.failed...)
}

// processorFunc adapts a plain function to the Processor interface, the same
// trick as http.HandlerFunc.
type processorFunc func(ctx context.Context, inc *model.Incident) (*model.InvestigationReport, error)

func (f processorFunc) Process(ctx context.Context, inc *model.Incident) (*model.InvestigationReport, error) {
	return f(ctx, inc)
}

func okReport() *model.InvestigationReport {
	return &model.InvestigationReport{
		Verdict: model.VerdictNoFailureDetected, Report: json.RawMessage(`{}`), LogCoverage: json.RawMessage(`{}`),
	}
}

var succeed = processorFunc(func(context.Context, *model.Incident) (*model.InvestigationReport, error) {
	return okReport(), nil
})

// incidents returns n claimed-looking incidents (lease token set, attempt 1).
func incidents(n int) []*model.Incident {
	out := make([]*model.Incident, n)
	for i := range out {
		tok := uuid.New()
		out[i] = &model.Incident{ID: uuid.New(), LeaseToken: &tok, AttemptCount: 1}
	}
	return out
}

func testConfig(concurrency int) Config {
	return Config{
		Concurrency:   concurrency,
		PollInterval:  time.Second,
		JobTimeout:    time.Minute,
		MaxAttempts:   3,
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

func TestPoolCompletesEachIncidentOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jobs := incidents(10)
		store := newFakeStore(jobs...)

		cancel, done := startPool(NewPool(store, succeed, testConfig(3), discard))
		synctest.Wait() // every worker has drained the queue and is idle
		cancel()
		<-done

		completed, failed := store.snapshot()
		if len(completed) != len(jobs) || len(failed) != 0 {
			t.Fatalf("completed=%d failed=%d, want %d and 0", len(completed), len(failed), len(jobs))
		}
	})
}

func TestPoolSettlesOutcomes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		proc         processorFunc
		completeErr  error
		wantComplete bool
		wantFailMsg  string // substring; "" means Fail must not be called
		wantOutcome  string // reported to the Observer
	}{
		{
			name: "success completes with duration",
			proc: processorFunc(func(context.Context, *model.Incident) (*model.InvestigationReport, error) {
				time.Sleep(3 * time.Second)
				return okReport(), nil
			}),
			wantComplete: true,
			wantOutcome:  "completed",
		},
		{
			name: "error fails",
			proc: processorFunc(func(context.Context, *model.Incident) (*model.InvestigationReport, error) {
				return nil, errors.New("loki down")
			}),
			wantFailMsg: "loki down",
			wantOutcome: "retry",
		},
		{
			name: "job timeout fails",
			proc: processorFunc(func(ctx context.Context, _ *model.Incident) (*model.InvestigationReport, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}),
			wantFailMsg: "deadline exceeded",
			wantOutcome: "retry",
		},
		{
			name:        "panic fails",
			proc:        processorFunc(func(context.Context, *model.Incident) (*model.InvestigationReport, error) { panic("boom") }),
			wantFailMsg: "processor panic: boom",
			wantOutcome: "retry",
		},
		{
			name:        "nil report fails",
			proc:        processorFunc(func(context.Context, *model.Incident) (*model.InvestigationReport, error) { return nil, nil }),
			wantFailMsg: "no report",
			wantOutcome: "retry",
		},
		{
			name:        "lease lost on complete is not turned into a failure",
			proc:        succeed,
			completeErr: repository.ErrLeaseLost,
			wantOutcome: "lease_lost",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				job := incidents(1)[0]
				store := newFakeStore(job)
				store.completeErr = tt.completeErr

				obs := &recordingObserver{}
				cfg := testConfig(1)
				cfg.Observer = obs
				cancel, done := startPool(NewPool(store, tt.proc, cfg, discard))
				time.Sleep(2 * time.Minute) // past the 1m job timeout, in fake time
				synctest.Wait()
				cancel()
				<-done

				if got := obs.get(); len(got) != 1 || got[0] != tt.wantOutcome {
					t.Errorf("observed %v, want [%s]", got, tt.wantOutcome)
				}
				completed, failed := store.snapshot()
				rep, ok := completed[job.ID]
				if ok != tt.wantComplete {
					t.Errorf("completed = %v, want %v", ok, tt.wantComplete)
				}
				if ok && rep.DurationMS != 3000 {
					t.Errorf("DurationMS = %d, want 3000", rep.DurationMS)
				}
				switch {
				case tt.wantFailMsg == "" && len(failed) != 0:
					t.Errorf("Fail called %v, want no call", failed)
				case tt.wantFailMsg != "" && (len(failed) != 1 || !strings.Contains(failed[0].errMsg, tt.wantFailMsg)):
					t.Errorf("Fail calls = %v, want one containing %q", failed, tt.wantFailMsg)
				}
			})
		})
	}
}

func TestPoolFailUsesBackoffForAttempt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		job := incidents(1)[0]
		job.AttemptCount = 2
		store := newFakeStore(job)
		fail := processorFunc(func(context.Context, *model.Incident) (*model.InvestigationReport, error) {
			return nil, errors.New("x")
		})

		cancel, done := startPool(NewPool(store, fail, testConfig(1), discard))
		synctest.Wait()
		cancel()
		<-done

		_, failed := store.snapshot()
		if len(failed) != 1 || failed[0].backoff != 20*time.Second {
			t.Errorf("Fail calls = %v, want one with backoff 20s", failed)
		}
	})
}

func TestPoolStopsClaimingAfterCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newFakeStore()
		cancel, done := startPool(NewPool(store, succeed, testConfig(2), discard))
		synctest.Wait()

		cancel()
		<-done
		store.mu.Lock()
		claimsAtStop := store.claims
		store.mu.Unlock()

		time.Sleep(time.Minute) // fake time: many poll intervals pass instantly
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.claims != claimsAtStop {
			t.Errorf("claims after stop: %d, want 0", store.claims-claimsAtStop)
		}
	})
}

func TestPoolShutdownGrace(t *testing.T) {
	t.Parallel()

	t.Run("in-flight job finishes within grace and is completed", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			job := incidents(1)[0]
			store := newFakeStore(job)
			proc := processorFunc(func(ctx context.Context, _ *model.Incident) (*model.InvestigationReport, error) {
				time.Sleep(5 * time.Second) // shorter than the grace period
				return okReport(), ctx.Err()
			})
			cancel, done := startPool(NewPool(store, proc, testConfig(1), discard))
			synctest.Wait() // the job is now sleeping

			start := time.Now()
			cancel()
			<-done
			if elapsed := time.Since(start); elapsed != 5*time.Second {
				t.Errorf("Run returned after %v, want 5s (the job's own duration)", elapsed)
			}
			if completed, _ := store.snapshot(); completed[job.ID] == nil {
				t.Error("job finished within grace but was not completed")
			}
		})
	})

	t.Run("job exceeding grace is released, not failed", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			store := newFakeStore(incidents(1)...)
			cfg := testConfig(1)
			cfg.JobTimeout = time.Hour // make sure grace, not the timeout, ends it
			proc := processorFunc(func(ctx context.Context, _ *model.Incident) (*model.InvestigationReport, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			cancel, done := startPool(NewPool(store, proc, cfg, discard))
			synctest.Wait()

			start := time.Now()
			cancel()
			<-done
			if elapsed := time.Since(start); elapsed != cfg.ShutdownGrace {
				t.Errorf("Run returned after %v, want %v", elapsed, cfg.ShutdownGrace)
			}
			completed, failed := store.snapshot()
			if len(completed) != 0 || len(failed) != 0 {
				t.Errorf("completed=%d failed=%d, want neither: shutdown is not the job's fault", len(completed), len(failed))
			}
			// Handed back at once, not left for the reaper after the lease.
			if got := store.releasedIDs(); len(got) != 1 {
				t.Errorf("released %v, want the abandoned job", got)
			}
		})
	})
}

func TestPoolSurvivesClaimErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		job := incidents(1)[0]
		store := newFakeStore(job)
		store.claimErrs = []error{errors.New("db down"), errors.New("db down")}

		cancel, done := startPool(NewPool(store, succeed, testConfig(1), discard))
		time.Sleep(10 * time.Second) // enough fake time for both error back-offs
		synctest.Wait()
		cancel()
		<-done

		if completed, _ := store.snapshot(); completed[job.ID] == nil {
			t.Error("job not completed after transient claim errors")
		}
	})
}

func TestRetryBackoff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{0, 10 * time.Second},
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{5, 160 * time.Second},
		{6, 5 * time.Minute}, // 320s capped
		{50, 5 * time.Minute},
	}
	for _, tt := range tests {
		if got := retryBackoff(tt.attempt); got != tt.want {
			t.Errorf("retryBackoff(%d) = %v, want %v", tt.attempt, got, tt.want)
		}
	}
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

// permanentErr is what a provider returns for, e.g., a bad API key.
type permanentErr struct{ perm bool }

func (e permanentErr) Error() string   { return "provider said no" }
func (e permanentErr) Permanent() bool { return e.perm }

func TestPoolPermanentErrorsFailAtOnce(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want int // maxAttempts passed to Fail
	}{
		{"plain error retries", errors.New("loki down"), 3},
		{"permanent, wrapped", fmt.Errorf("analyze with gemini: %w", permanentErr{perm: true}), 0},
		{"Permanent() false retries", permanentErr{perm: false}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newFakeStore(incidents(1)...)
				fail := processorFunc(func(context.Context, *model.Incident) (*model.InvestigationReport, error) {
					return nil, tt.err
				})
				cancel, done := startPool(NewPool(store, fail, testConfig(1), discard))
				synctest.Wait()
				cancel()
				<-done

				_, failed := store.snapshot()
				if len(failed) != 1 || failed[0].maxAttempts != tt.want {
					t.Errorf("Fail calls = %+v, want one with maxAttempts %d", failed, tt.want)
				}
			})
		})
	}
}

type recordingObserver struct {
	mu       sync.Mutex
	outcomes []string
}

func (r *recordingObserver) InvestigationSettled(outcome string, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outcomes = append(r.outcomes, outcome)
}

func (r *recordingObserver) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.outcomes...)
}
