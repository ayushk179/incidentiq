package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/ayushk179/incidentiq/internal/model"
)

// Processor runs one investigation end to end: fetch, correlate, number
// the lines, analyze, and build the report row. It satisfies
// worker.Processor; any error it returns makes the worker record a failed
// attempt (retried with backoff, see docs/job-queue.md).
type Processor struct {
	fetcher    *Fetcher
	correlator *Correlator
	provider   Provider
	logger     *slog.Logger
}

func NewProcessor(f *Fetcher, c *Correlator, p Provider, logger *slog.Logger) *Processor {
	return &Processor{fetcher: f, correlator: c, provider: p, logger: logger.With("component", "investigation")}
}

// logCoverage is what goes into investigation_reports.log_coverage. The
// embedded Coverage's fields are promoted, so its JSON keys sit at the top
// level next to "correlation" and "lines".
type logCoverage struct {
	Coverage
	Correlation Stats `json:"correlation"`
	Lines       int   `json:"lines"`
}

func (p *Processor) Process(ctx context.Context, inc *model.Incident) (*model.InvestigationReport, error) {
	in := FetchInput{Services: inc.Services, Start: inc.WindowStart, End: inc.WindowEnd}
	if inc.RequestID != nil {
		in.RequestID = *inc.RequestID
	}

	ev, err := p.fetcher.Fetch(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("fetch logs: %w", err)
	}
	corr := p.correlator.Correlate(ev)
	lines := AssignLineIDs(corr)

	p.logger.Info("evidence ready",
		"incident_id", inc.ID, "request_ids", ev.RequestIDs,
		"events", corr.Stats.Events, "duplicates", corr.Stats.Duplicates, "lines", len(lines))

	an, err := p.provider.Analyze(ctx, AnalysisInput{
		Incident: inc, Correlation: corr, Lines: lines, Coverage: ev.Coverage,
	})
	if err != nil {
		return nil, fmt.Errorf("analyze with %s: %w", p.provider.Name(), err)
	}

	reportJSON, err := json.Marshal(an.Report)
	if err != nil {
		return nil, fmt.Errorf("encode report: %w", err)
	}
	coverageJSON, err := json.Marshal(logCoverage{Coverage: ev.Coverage, Correlation: corr.Stats, Lines: len(lines)})
	if err != nil {
		return nil, fmt.Errorf("encode coverage: %w", err)
	}

	return &model.InvestigationReport{
		Verdict:          an.Report.Verdict,
		Summary:          an.Report.Summary,
		AffectedServices: an.Report.AffectedServices,
		Report:           reportJSON,
		LogCoverage:      coverageJSON,
		LLMProvider:      p.provider.Name(),
		LLMModel:         p.provider.Model(),
		PromptTokens:     an.PromptTokens,
		CompletionTokens: an.CompletionTokens,
		// DurationMS is set by the worker pool, which times the attempt.
	}, nil
}
