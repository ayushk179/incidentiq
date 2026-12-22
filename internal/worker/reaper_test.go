package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

// fakeReapStore returns the queued batches in order, then empty results.
type fakeReapStore struct {
	mu      sync.Mutex
	batches [][]repository.ReapedIncident
	errs    []error
	calls   int
}

func (f *fakeReapStore) ReapExpired(_ context.Context, _, _ int) ([]repository.ReapedIncident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return nil, err
	}
	if len(f.batches) == 0 {
		return nil, nil
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	return b, nil
}

func (f *fakeReapStore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func batch(n int) []repository.ReapedIncident {
	out := make([]repository.ReapedIncident, n)
	for i := range out {
		out[i] = repository.ReapedIncident{ID: uuid.New(), Status: model.StatusPending}
	}
	return out
}

func startReaper(r *Reaper) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()
	return cancel, done
}

func TestReaperDrainsFullBatchesInOneTick(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Two full batches and a partial one: all three in the first tick.
		store := &fakeReapStore{batches: [][]repository.ReapedIncident{
			batch(reapBatch), batch(reapBatch), batch(3),
		}}
		cancel, done := startReaper(NewReaper(store, 30*time.Second, 3, discard))
		synctest.Wait()

		if got := store.callCount(); got != 3 {
			t.Errorf("calls in first tick = %d, want 3", got)
		}
		cancel()
		<-done
	})
}

func TestReaperRunsEveryIntervalAndSurvivesErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := &fakeReapStore{errs: []error{errors.New("db down")}}
		cancel, done := startReaper(NewReaper(store, 30*time.Second, 3, discard))
		synctest.Wait()
		if got := store.callCount(); got != 1 {
			t.Fatalf("calls at start = %d, want 1 (immediate reap)", got)
		}

		// Each wait is 22.5s-37.5s (±25% jitter), so 2 minutes holds 3-5 more ticks.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if got := store.callCount(); got < 4 || got > 6 {
			t.Errorf("calls after 2m = %d, want 4-6", got)
		}
		cancel()
		<-done
	})
}
