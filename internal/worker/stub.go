package worker

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/ayushk179/incidentiq/internal/model"
)

// StubProcessor is a placeholder Processor until the investigation pipeline
// exists (Phase 3, last step). It returns a clearly labelled placeholder
// report, so the full job lifecycle (claim -> complete -> report) can be
// exercised end to end now.
type StubProcessor struct {
	Logger *slog.Logger
}

func (sp StubProcessor) Process(_ context.Context, inc *model.Incident) (*model.InvestigationReport, error) {
	sp.Logger.Info("processing incident (stub)",
		"incident_id", inc.ID, "services", inc.Services,
		"window_start", inc.WindowStart, "window_end", inc.WindowEnd)

	return &model.InvestigationReport{
		Verdict:          model.VerdictInsufficientEvidence,
		Summary:          "stub: investigation pipeline not implemented yet",
		AffectedServices: []string{},
		Report:           json.RawMessage(`{"stub": true}`),
		LogCoverage:      json.RawMessage(`{}`),
		LLMProvider:      "none",
		LLMModel:         "none",
	}, nil
}
