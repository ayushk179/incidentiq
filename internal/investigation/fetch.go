package investigation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
)

const (
	// DefaultFetchConcurrency bounds Loki requests in flight per
	// investigation (not per process; see docs/job-queue.md, deferred).
	DefaultFetchConcurrency = 4

	// errorLineBudget is the per-service line budget for phase 1. Smaller
	// than the trace budget: error lines feed ranking and context, and an
	// error storm should not crowd out the request traces.
	errorLineBudget = 1000

	// sampleSlices: when a service's error lines exceed the budget, its
	// period is re-read as this many equal slices of budget/sampleSlices
	// lines each, so every part of it is represented (see sampleNoisy).
	sampleSlices = 10
)

// SampleSlice is one part of a period whose error lines were read
// separately. If it was truncated, the lines read stand for more lines:
// see sliceWeight.
type SampleSlice struct {
	Start, End time.Time
	Truncated  bool
	LastAt     time.Time // the last line read; meaningful when Truncated
}

// LogQuerier is the one Loki operation the fetcher needs; *loki.Client
// satisfies it, tests use a fake.
type LogQuerier interface {
	QueryRange(ctx context.Context, q loki.Query) (loki.Result, error)
}

type FetchConfig struct {
	Concurrency int // Loki requests in flight per investigation
	TopN        int // request IDs to follow when none is supplied

	// BaselineWindow: how far before the window to read error lines, to
	// tell new errors from this service's usual ones. 0 turns it off.
	BaselineWindow time.Duration
}

// Fetcher retrieves the logs for one investigation.
type Fetcher struct {
	loki LogQuerier
	cfg  FetchConfig
}

func NewFetcher(q LogQuerier, cfg FetchConfig) *Fetcher {
	if cfg.Concurrency < 1 {
		cfg.Concurrency = DefaultFetchConcurrency
	}
	if cfg.TopN < 1 {
		cfg.TopN = DefaultTopN
	}
	return &Fetcher{loki: q, cfg: cfg}
}

// FetchInput says what to investigate.
type FetchInput struct {
	Services   []string
	RequestID  string // optional; when empty, request IDs are discovered
	Start, End time.Time
	Anchor     time.Time // when an alert fired; zero for API incidents
}

// Trace is the log of one request in one service.
type Trace struct {
	Service   string
	RequestID string
	Entries   []loki.Entry
}

// Evidence is everything fetched for one investigation.
type Evidence struct {
	// ErrorLines per service (phase 1), including partial results of
	// failed fetches.
	ErrorLines map[string][]loki.Entry
	RequestIDs []string   // followed in phase 2, best first
	Traces     []Trace    // phase 2, ordered by request rank, then service
	Discovery  *Discovery // nil when the request ID was supplied
	Coverage   Coverage
}

// Coverage records what was actually looked at, stored with the report
// (log_coverage), so readers can judge the verdict against its inputs.
type Coverage struct {
	ErrorFetches    []FetchCoverage   `json:"errorFetches"`
	BaselineFetches []FetchCoverage   `json:"baselineFetches,omitempty"`
	TraceFetches    []FetchCoverage   `json:"traceFetches"`
	Discovery       *DiscoverySummary `json:"discovery,omitempty"`
}

// FetchCoverage describes one Loki query.
type FetchCoverage struct {
	Service              string `json:"service"`
	RequestID            string `json:"requestId,omitempty"`
	Query                string `json:"query"`
	Lines                int    `json:"lines"`
	Pages                int    `json:"pages"`
	Truncated            bool   `json:"truncated,omitempty"`
	SkippedSameTimestamp bool   `json:"skippedSameTimestamp,omitempty"`
	SampledSlices        int    `json:"sampledSlices,omitempty"` // over budget: re-read as this many time slices
	Error                string `json:"error,omitempty"`
	DurationMS           int64  `json:"durationMs"`
}

// DiscoverySummary is the part of a Discovery worth persisting.
type DiscoverySummary struct {
	Candidates   []Candidate      `json:"candidates"`
	ErrorLines   int              `json:"errorLines"`
	Unattributed int              `json:"unattributed"`
	Truncated    bool             `json:"truncated,omitempty"`
	Burst        *Burst           `json:"burst,omitempty"`
	Baseline     *BaselineSummary `json:"baseline,omitempty"`
}

// BaselineSummary records what the baseline was built from.
type BaselineSummary struct {
	// Status: ok; truncated (some service hit its line budget: it was
	// sampled across time slices and its lines weighted); partial (some services failed: their candidates
	// use in-window signals only); failed (none: ranking as without a
	// baseline); off (BaselineWindow is 0).
	Status string    `json:"status"`
	Start  time.Time `json:"start,omitzero"`
	End    time.Time `json:"end,omitzero"`
	Lines  int       `json:"lines"`
}

// ErrNoLogs means every error-line query failed: Loki is effectively
// unreachable, so the attempt should fail and be retried later rather than
// produce a report built on nothing.
var ErrNoLogs = errors.New("no logs could be fetched")

// fetchOutcome is the result of one query, success or not.
type fetchOutcome struct {
	query    loki.Query
	result   loki.Result
	err      error
	duration time.Duration
	samples  []SampleSlice // set when the query was re-read in slices
}

// Fetch runs both phases:
//
//  1. error lines of every service, concurrently (always: they are context,
//     and they drive discovery when no request ID is supplied)
//  2. the full log of each (service, request ID) pair, concurrently, with
//     no level filter, so a root cause that logged no error is still seen
//
// Partial failure: a failed query is recorded in Coverage and its partial
// entries are kept. Fetch returns an error only if ctx ends or every
// phase-1 query fails (ErrNoLogs).
func (f *Fetcher) Fetch(ctx context.Context, in FetchInput) (*Evidence, error) {
	if len(in.Services) == 0 {
		return nil, errors.New("fetch: no services")
	}

	// Phase 1: error lines, and when discovery will run, the same for the
	// baseline period just before the window, in the same concurrent
	// batch so it adds no latency of its own.
	queries := make([]loki.Query, len(in.Services))
	for i, svc := range in.Services {
		queries[i] = loki.Query{
			Service: svc, Level: loki.LevelError,
			Start: in.Start, End: in.End, MaxLines: errorLineBudget,
		}
	}
	baselineOn := in.RequestID == "" && f.cfg.BaselineWindow > 0
	if baselineOn {
		for _, svc := range in.Services {
			queries = append(queries, loki.Query{
				Service: svc, Level: loki.LevelError,
				Start: in.Start.Add(-f.cfg.BaselineWindow), End: in.Start, MaxLines: errorLineBudget,
			})
		}
	}
	outcomes := fanOut(ctx, queries, f.cfg.Concurrency, f.run)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fetch error lines: %w", err)
	}
	f.sampleNoisy(ctx, outcomes)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fetch error lines: %w", err)
	}
	phase1, baseline := outcomes[:len(in.Services)], outcomes[len(in.Services):]

	ev := &Evidence{ErrorLines: make(map[string][]loki.Entry, len(in.Services))}
	results := make(map[string]loki.Result, len(in.Services))
	var errs []error
	for _, o := range phase1 {
		ev.ErrorLines[o.query.Service] = o.result.Entries
		results[o.query.Service] = o.result
		ev.Coverage.ErrorFetches = append(ev.Coverage.ErrorFetches, coverageOf(o))
		if o.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", o.query.Service, o.err))
		}
	}
	if len(errs) == len(phase1) {
		return nil, fmt.Errorf("fetch: all %d error-line queries failed: %w: %w",
			len(phase1), ErrNoLogs, errors.Join(errs...))
	}

	// Which requests to follow.
	if in.RequestID != "" {
		ev.RequestIDs = []string{in.RequestID}
	} else {
		opts := DiscoverOptions{TopN: f.cfg.TopN, Start: in.Start, End: in.End, Anchor: in.Anchor,
			Samples: samplesOf(phase1)}
		summary := &BaselineSummary{Status: "off"}
		if baselineOn {
			opts.Baseline, summary = f.baselineInput(in, baseline)
			for _, o := range baseline {
				ev.Coverage.BaselineFetches = append(ev.Coverage.BaselineFetches, coverageOf(o))
			}
		}
		d := Discover(results, opts)
		ev.Discovery = &d
		ev.RequestIDs = d.RequestIDs
		ev.Coverage.Discovery = &DiscoverySummary{
			Candidates:   d.Candidates,
			ErrorLines:   d.ErrorLines,
			Unattributed: len(d.Unattributed),
			Truncated:    d.Truncated,
			Burst:        d.Burst,
			Baseline:     summary,
		}
	}
	if len(ev.RequestIDs) == 0 {
		return ev, nil // no errors anywhere: nothing to trace
	}

	// Phase 2: request traces, best-ranked request first.
	var traceQueries []loki.Query
	for _, id := range ev.RequestIDs {
		for _, svc := range in.Services {
			traceQueries = append(traceQueries, loki.Query{
				Service: svc, RequestID: id, Start: in.Start, End: in.End,
			})
		}
	}
	phase2 := fanOut(ctx, traceQueries, f.cfg.Concurrency, f.run)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fetch traces: %w", err)
	}
	for _, o := range phase2 {
		ev.Traces = append(ev.Traces, Trace{
			Service: o.query.Service, RequestID: o.query.RequestID, Entries: o.result.Entries,
		})
		ev.Coverage.TraceFetches = append(ev.Coverage.TraceFetches, coverageOf(o))
	}
	return ev, nil
}

// run executes one query; it is the fn passed to fanOut.
func (f *Fetcher) run(ctx context.Context, q loki.Query) fetchOutcome {
	start := time.Now()
	res, err := f.loki.QueryRange(ctx, q)
	return fetchOutcome{query: q, result: res, err: err, duration: time.Since(start)}
}

func coverageOf(o fetchOutcome) FetchCoverage {
	c := FetchCoverage{
		Service:              o.query.Service,
		RequestID:            o.query.RequestID,
		Query:                o.result.Query,
		Lines:                len(o.result.Entries),
		Pages:                o.result.Pages,
		Truncated:            o.result.Truncated,
		SkippedSameTimestamp: o.result.SkippedSameTimestamp,
		SampledSlices:        len(o.samples),
		DurationMS:           o.duration.Milliseconds(),
	}
	if c.Query == "" {
		// The client failed before building a result; record the intended query.
		c.Query, _ = o.query.LogQL()
	}
	if o.err != nil {
		c.Error = o.err.Error()
	}
	return c
}

// baselineInput keeps the baseline fetches that succeeded. A failed one is
// left out rather than used partially: half a baseline would make errors
// look new that were merely not read. If none succeeded, there is no
// baseline and ranking uses in-window signals only.
func (f *Fetcher) baselineInput(in FetchInput, outcomes []fetchOutcome) (*BaselineInput, *BaselineSummary) {
	b := &BaselineInput{Start: in.Start.Add(-f.cfg.BaselineWindow), End: in.Start,
		ByService: map[string]loki.Result{}, Samples: samplesOf(outcomes)}
	s := &BaselineSummary{Status: "ok", Start: b.Start, End: b.End}
	failed := 0
	for _, o := range outcomes {
		if o.err != nil {
			failed++
			continue
		}
		b.ByService[o.query.Service] = o.result
		s.Lines += len(o.result.Entries)
		if o.result.Truncated && s.Status == "ok" {
			s.Status = "truncated"
		}
	}
	switch {
	case failed == len(outcomes):
		return nil, &BaselineSummary{Status: "failed", Start: b.Start, End: b.End}
	case failed > 0:
		s.Status = "partial"
	}
	return b, s
}

// sampleNoisy re-reads every successful error-line query that hit its
// budget as sampleSlices equal time slices of budget/sampleSlices lines,
// concurrently, and replaces its result with the merged slices.
//
// Why: Loki returns the oldest lines first, so on a noisy service a
// truncated read holds only the start of the period, and an incident near
// its end, usually the part that matters, would never be seen. Quiet
// services fit the budget and are read once, exactly, as before; only
// noisy ones pay for the extra queries. The total kept stays within the
// budget. Discovery weights sampled lines so rates still estimate the
// true counts (sliceWeight).
//
// If any slice fails, the service keeps its first, oldest-first read:
// a partial sample would misstate rates; a known-truncated read does not.
func (f *Fetcher) sampleNoisy(ctx context.Context, outcomes []fetchOutcome) {
	type sliceQuery struct {
		owner int
		q     loki.Query
	}
	var sqs []sliceQuery
	for i, o := range outcomes {
		if o.err != nil || !o.result.Truncated {
			continue
		}
		width := o.query.End.Sub(o.query.Start) / sampleSlices
		if width <= 0 {
			continue
		}
		for k := range sampleSlices {
			q := o.query
			q.Start = o.query.Start.Add(time.Duration(k) * width)
			if k < sampleSlices-1 {
				q.End = q.Start.Add(width)
			}
			q.MaxLines = max(errorLineBudget/sampleSlices, 1)
			sqs = append(sqs, sliceQuery{owner: i, q: q})
		}
	}
	if len(sqs) == 0 {
		return
	}
	results := fanOut(ctx, sqs, f.cfg.Concurrency, func(ctx context.Context, s sliceQuery) fetchOutcome {
		return f.run(ctx, s.q)
	})

	failed := make(map[int]bool)
	merged := make(map[int]*fetchOutcome)
	for j, r := range results {
		i := sqs[j].owner
		if r.err != nil {
			failed[i] = true
			continue
		}
		m, ok := merged[i]
		if !ok {
			m = &fetchOutcome{query: outcomes[i].query, duration: outcomes[i].duration}
			m.result.Query = outcomes[i].result.Query
			m.result.Pages = outcomes[i].result.Pages
			merged[i] = m
		}
		// Slices are in time order, and each slice's lines are too.
		m.result.Entries = append(m.result.Entries, r.result.Entries...)
		m.result.Pages += r.result.Pages
		m.result.Truncated = m.result.Truncated || r.result.Truncated
		m.result.SkippedSameTimestamp = m.result.SkippedSameTimestamp || r.result.SkippedSameTimestamp
		m.duration = max(m.duration, outcomes[i].duration+r.duration) // slices run concurrently
		s := SampleSlice{Start: r.query.Start, End: r.query.End, Truncated: r.result.Truncated}
		if n := len(r.result.Entries); n > 0 {
			s.LastAt = r.result.Entries[n-1].Timestamp
		}
		m.samples = append(m.samples, s)
	}
	for i, m := range merged {
		if !failed[i] {
			outcomes[i] = *m
		}
	}
}

// samplesOf returns the slices of each sampled outcome, by service.
func samplesOf(outcomes []fetchOutcome) map[string][]SampleSlice {
	out := make(map[string][]SampleSlice)
	for _, o := range outcomes {
		if o.err == nil && len(o.samples) > 0 {
			out[o.query.Service] = o.samples
		}
	}
	return out
}
