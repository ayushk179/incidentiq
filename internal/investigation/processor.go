package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"errors"
	"github.com/ayushk179/incidentiq/internal/model"
	"time"
)

// Processor runs one investigation end to end: fetch, correlate, build the
// context (redact, number, budget, render), analyze, and build the report row. It satisfies
// worker.Processor; any error it returns makes the worker record a failed
// attempt (retried with backoff, see docs/job-queue.md).
type Processor struct {
	fetcher    *Fetcher
	correlator *Correlator
	builder    *ContextBuilder
	provider   Provider
	logger     *slog.Logger
	observer   Observer
}

func NewProcessor(f *Fetcher, c *Correlator, b *ContextBuilder, p Provider, logger *slog.Logger) *Processor {
	return &Processor{fetcher: f, correlator: c, builder: b, provider: p,
		logger: logger.With("component", "investigation"), observer: noObserver{}}
}

// Observer receives pipeline timings and model usage (metrics).
type Observer interface {
	Stage(stage string, d time.Duration) // fetch, correlate, context, llm
	LLMCall(provider, outcome string, d time.Duration)
	LLMTokens(provider string, prompt, completion int)
	Baseline(status string) // ok, truncated, partial, failed, off
}

type noObserver struct{}

func (noObserver) Stage(string, time.Duration)           {}
func (noObserver) LLMCall(string, string, time.Duration) {}
func (noObserver) LLMTokens(string, int, int)            {}
func (noObserver) Baseline(string)                       {}

// WithObserver sets the observer and returns p, for use at construction.
func (p *Processor) WithObserver(o Observer) *Processor {
	if o != nil {
		p.observer = o
	}
	return p
}

// timed runs f and reports its duration as stage.
func timed[T any](o Observer, stage string, f func() T) T {
	start := time.Now()
	defer func() { o.Stage(stage, time.Since(start)) }()
	return f()
}

// maxAnalyses is the first answer plus one repair.
const maxAnalyses = 2

// logCoverage is what goes into investigation_reports.log_coverage. The
// embedded Coverage's fields are promoted, so its JSON keys sit at the top
// level next to "correlation", "context" and "validation".
type logCoverage struct {
	Coverage
	Correlation Stats        `json:"correlation"`
	Context     ContextStats `json:"context"`
	Validation  validation   `json:"validation"`
	// LLMCalls are the provider's requests for the accepted answer and its
	// repair, retries included: why an analysis was slow.
	LLMCalls []ProviderCall `json:"llmCalls,omitempty"`
}

// validation records how the answer was accepted, for the evaluation
// harness: how often does a model need a repair, and for what?
type validation struct {
	Attempts      int       `json:"attempts"`
	FirstProblems []Problem `json:"firstProblems,omitempty"`
}

// incidentFetchInput is what an incident asks the fetcher for. An alert's start
// time anchors the burst search (see DiscoverOptions.Anchor).
func incidentFetchInput(inc *model.Incident) FetchInput {
	in := FetchInput{Services: inc.Services, Start: inc.WindowStart, End: inc.WindowEnd}
	if inc.AlertStartedAt != nil {
		in.Anchor = *inc.AlertStartedAt
	}
	if inc.RequestID != nil {
		in.RequestID = *inc.RequestID
	}
	return in
}

func (p *Processor) Process(ctx context.Context, inc *model.Incident) (*model.InvestigationReport, error) {
	start := time.Now()
	ev, err := p.fetcher.Fetch(ctx, incidentFetchInput(inc))
	p.observer.Stage("fetch", time.Since(start))
	if err != nil {
		return nil, fmt.Errorf("fetch logs: %w", err)
	}
	if d := ev.Coverage.Discovery; d != nil && d.Baseline != nil {
		p.observer.Baseline(d.Baseline.Status)
	}
	corr := timed(p.observer, "correlate", func() Correlation { return p.correlator.Correlate(ev) })
	ai := timed(p.observer, "context", func() AnalysisInput { return p.builder.Build(inc, corr, ev.Coverage) })

	// Counts only: never log the evidence or the prompt itself.
	p.logger.Info("context ready",
		"incident_id", inc.ID, "request_ids", ev.RequestIDs,
		"events", corr.Stats.Events, "lines_included", ai.Context.Included,
		"lines_dropped", ai.Context.Dropped, "evidence_chars", ai.Context.EvidenceChars,
		"redactions", ai.Context.Redactions)

	start = time.Now()
	doc, an, val, err := p.analyze(ctx, inc, ai)
	p.observer.Stage("llm", time.Since(start))
	if err != nil {
		return nil, err
	}

	doc.Evidence = citedEvidence(doc, ai.Lines)
	reportJSON, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode report: %w", err)
	}
	coverageJSON, err := json.Marshal(logCoverage{
		Coverage: ai.Coverage, Correlation: corr.Stats, Context: ai.Context, Validation: val,
		LLMCalls: an.Calls,
	})
	if err != nil {
		return nil, fmt.Errorf("encode coverage: %w", err)
	}

	return &model.InvestigationReport{
		Verdict:          doc.Verdict,
		Summary:          doc.Summary,
		AffectedServices: doc.AffectedServices,
		Report:           reportJSON, // re-encoded from the parsed document, not the raw text
		LogCoverage:      coverageJSON,
		LLMProvider:      p.provider.Name(),
		LLMModel:         p.provider.Model(),
		PromptTokens:     an.PromptTokens,
		CompletionTokens: an.CompletionTokens,
		// DurationMS is set by the worker pool, which times the attempt.
	}, nil
}

// analyze asks the provider, parses and validates the answer, and asks
// once more with the problems if it is invalid. The returned Analysis
// carries the token counts of all calls added up.
func (p *Processor) analyze(ctx context.Context, inc *model.Incident, ai AnalysisInput) (model.ReportDocument, Analysis, validation, error) {
	var (
		total Analysis
		val   validation
	)
	for {
		val.Attempts++
		start := time.Now()
		an, err := p.provider.Analyze(ctx, ai)
		p.observeCalls(an, err, time.Since(start))
		if err != nil {
			return model.ReportDocument{}, total, val, fmt.Errorf("analyze with %s: %w", p.provider.Name(), err)
		}
		total.PromptTokens = addTokens(total.PromptTokens, an.PromptTokens)
		total.CompletionTokens = addTokens(total.CompletionTokens, an.CompletionTokens)
		total.Calls = append(total.Calls, an.Calls...)

		doc, problems := ParseReport(an.Output)
		if len(problems) == 0 {
			problems = Validate(doc, ai)
		}
		if len(problems) == 0 {
			return doc, total, val, nil
		}

		p.logger.Warn("provider output failed validation",
			"incident_id", inc.ID, "provider", p.provider.Name(), "attempt", val.Attempts,
			"problems", len(problems), "first_problem", problems[0].String())
		if val.Attempts == 1 {
			val.FirstProblems = problems
		}
		if val.Attempts >= maxAnalyses {
			return model.ReportDocument{}, total, val, fmt.Errorf("%w after %d attempts: %s",
				ErrInvalidOutput, val.Attempts, summarizeProblems(problems))
		}
		ai.Repair = &Repair{Previous: an.Output, Problems: problems}
	}
}

// observeCalls reports each model request of one Analyze call. Providers
// that make no HTTP requests (the mock) report none, so one call is
// recorded for them, timed here, and the dashboards work in the demo.
func (p *Processor) observeCalls(an *Analysis, err error, d time.Duration) {
	name := p.provider.Name()
	var calls []ProviderCall
	if err != nil {
		var ce *CallsError
		if errors.As(err, &ce) {
			calls = ce.Calls
		} else {
			calls = []ProviderCall{{Outcome: "error", DurationMS: d.Milliseconds()}}
		}
	} else {
		calls = an.Calls
		if len(calls) == 0 {
			calls = []ProviderCall{{Outcome: "ok", DurationMS: d.Milliseconds()}}
		}
		if an.PromptTokens != nil && an.CompletionTokens != nil {
			p.observer.LLMTokens(name, *an.PromptTokens, *an.CompletionTokens)
		}
	}
	for _, c := range calls {
		p.observer.LLMCall(name, c.Outcome, time.Duration(c.DurationMS)*time.Millisecond)
	}
}

// addTokens adds a provider's count to a running total; nil means unknown
// and stays nil only if every call reported nil.
func addTokens(total, n *int) *int {
	if n == nil {
		return total
	}
	sum := *n
	if total != nil {
		sum += *total
	}
	return &sum
}
