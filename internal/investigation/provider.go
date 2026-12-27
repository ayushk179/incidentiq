package investigation

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/ayushk179/incidentiq/internal/model"
)

// Provider analyzes the evidence and answers with a report as raw JSON
// text. It does not validate its own answer: the processor parses and
// validates every provider's output the same way (validate.go), and asks
// once for a repair when it is invalid.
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

	// Repair is set on the second call, after the first answer failed
	// validation. LLM providers send Previous as their earlier turn, then
	// RepairPrompt(Problems).
	Repair *Repair
}

// Repair carries a rejected answer and why it was rejected.
type Repair struct {
	Previous string
	Problems []Problem
}

// Analysis is a provider's answer.
type Analysis struct {
	Output           string // the report as JSON text, exactly as the provider produced it
	PromptTokens     *int   // nil when the provider has no token cost (mock)
	CompletionTokens *int

	// Calls records each request the provider made for this answer,
	// retries included. Empty for providers that make none (mock).
	Calls []ProviderCall
}

// ProviderCall is one request to a model API, for diagnosing slow or
// failed analyses: counters say how many retries happened, these say why.
type ProviderCall struct {
	// Outcome: ok, timeout (this request's own deadline), cancelled (the
	// job's deadline or shutdown), rate_limited, quota_day, http_<code>,
	// transport, blocked, bad_response.
	Outcome    string `json:"outcome"`
	DurationMS int64  `json:"durationMs"`
	WaitMS     int64  `json:"waitMs,omitempty"` // rate limiter + backoff before it
}

// CallsError is returned by a provider whose Analyze failed after making
// requests, so the calls are not lost with the error. Find it with
// errors.As; Unwrap keeps the cause visible (e.g. Permanent()).
type CallsError struct {
	Err   error
	Calls []ProviderCall
}

func (e *CallsError) Error() string { return e.Err.Error() + " [" + SummarizeCalls(e.Calls) + "]" }
func (e *CallsError) Unwrap() error { return e.Err }

// SummarizeCalls renders calls compactly for errors and logs, e.g.
// "3 requests: timeout 60.0s, timeout 60.0s, http_503 0.4s".
func SummarizeCalls(calls []ProviderCall) string {
	parts := make([]string, len(calls))
	for i, c := range calls {
		parts[i] = fmt.Sprintf("%s %.1fs", c.Outcome, float64(c.DurationMS)/1000)
	}
	noun := "requests"
	if len(calls) == 1 {
		noun = "request"
	}
	return fmt.Sprintf("%d %s: %s", len(calls), noun, strings.Join(parts, ", "))
}

// Line is a log event with the stable ID reports cite ("L001").
type Line struct {
	ID    string
	Event Event
	Text  string // as rendered in the prompt; set for the lines sent
}

// AssignLineIDs numbers the evidence deterministically: request timelines
// in rank order, then the other errors. Each event appears exactly once
// (a request's events carry its ID; other errors carry no followed ID).
//
// The context builder calls this after redaction and before the size
// budget, so an event keeps its ID whether or not it fits.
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
