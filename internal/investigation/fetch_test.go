package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
)

// ---- fanOut ----

func TestFanOutBoundsConcurrencyAndKeepsOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var inFlight, maxInFlight atomic.Int32
		items := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}

		start := time.Now()
		got := fanOut(context.Background(), items, 3, func(_ context.Context, i int) string {
			n := inFlight.Add(1)
			for {
				m := maxInFlight.Load()
				if n <= m || maxInFlight.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(time.Second) // fake time: instant, but all calls overlap
			inFlight.Add(-1)
			return fmt.Sprintf("r%d", i)
		})

		if want := []string{"r0", "r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8", "r9"}; !slices.Equal(got, want) {
			t.Errorf("results = %v, want input order", got)
		}
		if m := maxInFlight.Load(); m != 3 {
			t.Errorf("max in flight = %d, want 3", m)
		}
		// 10 one-second calls, 3 at a time: ceil(10/3) = 4 rounds.
		if elapsed := time.Since(start); elapsed != 4*time.Second {
			t.Errorf("took %v, want 4s", elapsed)
		}
	})
}

func TestFanOutDoesNotCancelSiblings(t *testing.T) {
	t.Parallel()
	got := fanOut(context.Background(), []int{1, 2, 3}, 2, func(_ context.Context, i int) error {
		if i == 1 {
			return errors.New("boom")
		}
		return nil
	})
	if got[0] == nil || got[1] != nil || got[2] != nil {
		t.Errorf("results = %v, want only the first to fail", got)
	}
}

func TestFanOutCancelledContextReturnsPromptly(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		got := fanOut(ctx, make([]int, 20), 1, func(ctx context.Context, _ int) error {
			select { // a well-behaved fn: stops when ctx ends
			case <-time.After(time.Hour):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if time.Since(start) != 0 {
			t.Errorf("took %v of fake time, want 0", time.Since(start))
		}
		for _, err := range got {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("result = %v, want context.Canceled", err)
			}
		}
	})
}

// ---- Fetcher ----

type fakeLog struct {
	svc, level, reqID, msg string
	sec                    int
}

// fakeQuerier answers queries from an in-memory log set, filtering the way
// Loki would, and records every query it receives.
type fakeQuerier struct {
	logs  []fakeLog
	fail  func(q loki.Query) error // optional failure injection
	delay time.Duration

	mu      sync.Mutex
	queries []loki.Query
}

func (f *fakeQuerier) QueryRange(ctx context.Context, q loki.Query) (loki.Result, error) {
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()

	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return loki.Result{}, ctx.Err()
		}
	}

	logql, _ := q.LogQL()
	res := loki.Result{Query: logql, Pages: 1}
	for _, l := range f.logs {
		if l.svc != q.Service || (q.Level != "" && l.level != q.Level) || (q.RequestID != "" && l.reqID != q.RequestID) {
			continue
		}
		res.Entries = append(res.Entries, loki.Entry{
			Timestamp: t0.Add(time.Duration(l.sec) * time.Second),
			Labels:    map[string]string{"service": l.svc, "level": l.level},
			Line:      fmt.Sprintf(`{"level":%q,"msg":%q,"request_id":%q}`, l.level, l.msg, l.reqID),
		})
	}
	if f.fail != nil {
		if err := f.fail(q); err != nil {
			res.Entries = res.Entries[:min(1, len(res.Entries))] // partial result
			return res, err
		}
	}
	return res, nil
}

func (f *fakeQuerier) recorded() []loki.Query {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.queries)
}

var services = []string{"order-service", "payment-service", "inventory-service"}

// Scenario B plus noise: inventory fails reqB; order-service logs the
// symptom; payment-service logs only INFO for reqB.
func scenarioB() []fakeLog {
	return []fakeLog{
		{svc: "order-service", level: "ERROR", reqID: "noise-1", msg: "decode order request", sec: 1},
		{svc: "order-service", level: "INFO", reqID: "reqB", msg: "received order", sec: 10},
		{svc: "payment-service", level: "INFO", reqID: "reqB", msg: "processing payment", sec: 11},
		{svc: "payment-service", level: "INFO", reqID: "reqB", msg: "payment completed", sec: 12},
		{svc: "inventory-service", level: "ERROR", reqID: "reqB", msg: "inventory unavailable", sec: 13},
		{svc: "order-service", level: "ERROR", reqID: "reqB", msg: "inventory reservation failed", sec: 14},
	}
}

func fetchInput(reqID string) FetchInput {
	return FetchInput{Services: services, RequestID: reqID, Start: t0, End: t0.Add(time.Hour)}
}

func TestFetchDiscoversAndTraces(t *testing.T) {
	t.Parallel()
	q := &fakeQuerier{logs: scenarioB()}
	ev, err := NewFetcher(q, FetchConfig{Concurrency: 2, TopN: 2}).Fetch(context.Background(), fetchInput(""))
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(ev.RequestIDs, []string{"reqB", "noise-1"}) {
		t.Errorf("RequestIDs = %v, want [reqB noise-1]", ev.RequestIDs)
	}
	if ev.Discovery == nil || ev.Coverage.Discovery == nil || ev.Coverage.Discovery.ErrorLines != 3 {
		t.Errorf("discovery not recorded: %+v", ev.Coverage.Discovery)
	}
	if len(ev.ErrorLines["order-service"]) != 2 || len(ev.ErrorLines["payment-service"]) != 0 {
		t.Errorf("error lines per service wrong: %d order, %d payment",
			len(ev.ErrorLines["order-service"]), len(ev.ErrorLines["payment-service"]))
	}

	// Phase 2: 2 requests x 3 services, best-ranked request first.
	if len(ev.Traces) != 6 || len(ev.Coverage.TraceFetches) != 6 {
		t.Fatalf("traces = %d, coverage = %d; want 6 each", len(ev.Traces), len(ev.Coverage.TraceFetches))
	}
	pay := ev.Traces[1] // reqB, payment-service
	if pay.RequestID != "reqB" || pay.Service != "payment-service" || len(pay.Entries) != 2 {
		t.Errorf("payment trace = %s/%s with %d lines; want reqB/payment-service with its 2 INFO lines",
			pay.RequestID, pay.Service, len(pay.Entries))
	}

	// Budgets: phase 1 uses the error budget, phase 2 the client default.
	for _, rq := range q.recorded() {
		if rq.Level == loki.LevelError && rq.MaxLines != errorLineBudget {
			t.Errorf("error query budget = %d, want %d", rq.MaxLines, errorLineBudget)
		}
		if rq.RequestID != "" && (rq.MaxLines != 0 || rq.Level != "") {
			t.Errorf("trace query must have no level filter and default budget: %+v", rq)
		}
	}
}

func TestFetchWithSuppliedRequestID(t *testing.T) {
	t.Parallel()
	q := &fakeQuerier{logs: scenarioB()}
	ev, err := NewFetcher(q, FetchConfig{}).Fetch(context.Background(), fetchInput("reqB"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Discovery != nil || ev.Coverage.Discovery != nil {
		t.Error("discovery must be skipped when a request ID is supplied")
	}
	if !slices.Equal(ev.RequestIDs, []string{"reqB"}) || len(ev.Traces) != 3 {
		t.Errorf("RequestIDs = %v, traces = %d; want [reqB] and 3", ev.RequestIDs, len(ev.Traces))
	}
	if len(ev.Coverage.ErrorFetches) != 3 {
		t.Errorf("error lines must still be fetched for context: %d fetches", len(ev.Coverage.ErrorFetches))
	}
}

func TestFetchPartialFailure(t *testing.T) {
	t.Parallel()
	errLoki := errors.New("loki: HTTP 503")

	tests := []struct {
		name        string
		fail        func(q loki.Query) error
		wantErr     error
		wantTraces  int
		checkResult func(t *testing.T, ev *Evidence)
	}{
		{
			name: "one service's error query fails: continue, record it, keep partial lines",
			fail: func(q loki.Query) error {
				if q.Level == loki.LevelError && q.Service == "order-service" {
					return errLoki
				}
				return nil
			},
			// Only order-service's first error line (noise-1) arrives, so
			// reqB is now seen in one service (inventory) instead of two and
			// loses its cross-service lead: missing data degrades ranking,
			// which is why coverage records the failure. Both IDs are still
			// within the top 3, so both are traced: 2 x 3 services.
			wantTraces: 6,
			checkResult: func(t *testing.T, ev *Evidence) {
				c := ev.Coverage.ErrorFetches[0]
				if c.Service != "order-service" || !strings.Contains(c.Error, "503") || c.Lines != 1 {
					t.Errorf("coverage = %+v, want order-service with the error and 1 partial line", c)
				}
				if !slices.Contains(ev.RequestIDs, "reqB") {
					t.Errorf("RequestIDs = %v, want reqB still found via inventory-service", ev.RequestIDs)
				}
			},
		},
		{
			name:    "every error query fails: ErrNoLogs, no trace queries",
			fail:    func(q loki.Query) error { return errLoki },
			wantErr: ErrNoLogs,
		},
		{
			name: "every trace query fails: continue with error lines only",
			fail: func(q loki.Query) error {
				if q.RequestID != "" {
					return errLoki
				}
				return nil
			},
			wantTraces: 6,
			checkResult: func(t *testing.T, ev *Evidence) {
				for _, c := range ev.Coverage.TraceFetches {
					if c.Error == "" {
						t.Errorf("trace fetch %s/%s has no recorded error", c.Service, c.RequestID)
					}
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := &fakeQuerier{logs: scenarioB(), fail: tt.fail}
			ev, err := NewFetcher(q, FetchConfig{}).Fetch(context.Background(), fetchInput(""))

			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				for _, rq := range q.recorded() {
					if rq.RequestID != "" {
						t.Errorf("trace query issued after phase 1 failed: %+v", rq)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want partial success", err)
			}
			if len(ev.Traces) != tt.wantTraces {
				t.Errorf("traces = %d, want %d", len(ev.Traces), tt.wantTraces)
			}
			tt.checkResult(t, ev)
		})
	}
}

func TestFetchNoErrorsMeansNoTraces(t *testing.T) {
	t.Parallel()
	q := &fakeQuerier{logs: []fakeLog{{svc: "order-service", level: "INFO", reqID: "r1", msg: "ok", sec: 1}}}
	ev, err := NewFetcher(q, FetchConfig{}).Fetch(context.Background(), fetchInput(""))
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.RequestIDs) != 0 || len(ev.Traces) != 0 || len(q.recorded()) != 3 {
		t.Errorf("ids=%v traces=%d queries=%d; want none, 0, 3 (phase 1 only)",
			ev.RequestIDs, len(ev.Traces), len(q.recorded()))
	}
}

func TestFetchStopsWhenContextEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		q := &fakeQuerier{logs: scenarioB(), delay: time.Hour}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		start := time.Now()
		_, err := NewFetcher(q, FetchConfig{}).Fetch(ctx, fetchInput(""))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed != 30*time.Second {
			t.Errorf("returned after %v, want 30s (the deadline)", elapsed)
		}
	})
}

func TestFetchRejectsNoServices(t *testing.T) {
	t.Parallel()
	if _, err := NewFetcher(&fakeQuerier{}, FetchConfig{}).Fetch(context.Background(), FetchInput{}); err == nil {
		t.Error("want error for empty service list")
	}
}

// Coverage is persisted as JSONB and read by humans: pin its shape.
func TestCoverageJSON(t *testing.T) {
	t.Parallel()
	q := &fakeQuerier{logs: scenarioB(), fail: func(q loki.Query) error {
		if q.Service == "payment-service" && q.RequestID != "" {
			return errors.New("timeout")
		}
		return nil
	}}
	ev, err := NewFetcher(q, FetchConfig{TopN: 1}).Fetch(context.Background(), fetchInput(""))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(ev.Coverage)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{
		`"errorFetches":[{"service":"order-service","query":"{service=\"order-service\", level=\"ERROR\"}","lines":2,"pages":1,"durationMs":`,
		`"requestId":"reqB"`,
		`"error":"timeout"`,
		`"discovery":{"candidates":[{"requestId":"reqB","services":["inventory-service","order-service"],"errorCount":2,`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("coverage JSON missing %s\nin: %s", want, s)
		}
	}
}

func TestFetchBaseline(t *testing.T) {
	t.Parallel()
	isBaseline := func(q loki.Query) bool { return q.End.Equal(t0) }
	tests := []struct {
		name       string
		cfg        FetchConfig
		reqID      string
		fail       func(loki.Query) error
		wantStatus string // "" = no discovery
		wantQs     int    // baseline queries issued
	}{
		{"on", FetchConfig{BaselineWindow: time.Hour}, "", nil, "ok", 3},
		{"off", FetchConfig{}, "", nil, "off", 0},
		{"request ID given: no discovery, no baseline", FetchConfig{BaselineWindow: time.Hour}, "reqB", nil, "", 0},
		{"one service failed", FetchConfig{BaselineWindow: time.Hour}, "", func(q loki.Query) error {
			if isBaseline(q) && q.Service == "payment-service" {
				return errors.New("loki 503")
			}
			return nil
		}, "partial", 3},
		{"all failed: the investigation goes on without it", FetchConfig{BaselineWindow: time.Hour}, "", func(q loki.Query) error {
			if isBaseline(q) {
				return errors.New("loki 503")
			}
			return nil
		}, "failed", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := &fakeQuerier{logs: scenarioB(), fail: tt.fail}
			ev, err := NewFetcher(q, tt.cfg).Fetch(context.Background(), fetchInput(tt.reqID))
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, rq := range q.recorded() {
				if isBaseline(rq) {
					n++
					if !rq.Start.Equal(t0.Add(-time.Hour)) || rq.Level != loki.LevelError {
						t.Errorf("baseline query %+v, want ERROR lines over the hour before", rq)
					}
				}
			}
			if n != tt.wantQs {
				t.Errorf("baseline queries = %d, want %d", n, tt.wantQs)
			}
			d := ev.Coverage.Discovery
			switch {
			case tt.wantStatus == "" && d != nil:
				t.Error("discovery ran with a request ID")
			case tt.wantStatus != "" && (d == nil || d.Baseline == nil || d.Baseline.Status != tt.wantStatus):
				t.Errorf("baseline = %+v, want status %s", d, tt.wantStatus)
			}
			if len(ev.Coverage.BaselineFetches) != tt.wantQs {
				t.Errorf("baseline coverage entries = %d, want %d", len(ev.Coverage.BaselineFetches), tt.wantQs)
			}
		})
	}
}
