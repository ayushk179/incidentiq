package investigation

import (
	"context"
	"fmt"
	"strconv"

	"github.com/ayushk179/incidentiq/internal/model"
)

// Provider analyzes correlated evidence and writes the report. This is the
// provisional shape; Phase 4 finalizes it with the real LLM provider, the
// context builder (redaction, size budget) and the output validator.
type Provider interface {
	Name() string  // stored as llm_provider, e.g. "mock"
	Model() string // stored as llm_model
	Analyze(ctx context.Context, in AnalysisInput) (*Analysis, error)
}

// AnalysisInput is everything a provider may look at, built by the
// ContextBuilder. Correlation and Lines are already redacted.
type AnalysisInput struct {
	Incident    *model.Incident
	Correlation Correlation
	Lines       []Line   // the lines sent, i.e. the only lines a report may cite
	Coverage    Coverage // what was (not) fetched, for uncertainties
	Context     ContextStats
	Prompt      Prompt // rendered text for LLM providers; the mock ignores it
}

// Analysis is a provider's answer.
type Analysis struct {
	Report           model.ReportDocument
	PromptTokens     *int // nil when the provider has no token cost (mock)
	CompletionTokens *int
}

// Line is a log event with the stable ID reports cite ("L001").
type Line struct {
	ID    string
	Event Event
}

// AssignLineIDs numbers the evidence deterministically: request timelines
// in rank order, then the other errors. Each event appears exactly once
// (a request's events carry its ID; other errors carry no followed ID).
//
// Minimal on purpose: Phase 4's context builder adds redaction and a size
// budget on top of this numbering.
func AssignLineIDs(c Correlation) []Line {
	var lines []Line
	add := func(e Event) {
		lines = append(lines, Line{ID: lineID(len(lines) + 1), Event: e})
	}
	for _, rt := range c.Requests {
		for _, e := range rt.Events {
			add(e)
		}
	}
	for _, e := range c.OtherErrors {
		add(e)
	}
	return lines
}

func lineID(n int) string {
	if n < 1000 {
		return fmt.Sprintf("L%03d", n)
	}
	return "L" + strconv.Itoa(n)
}
