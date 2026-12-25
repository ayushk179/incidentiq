package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/model"
)

// maxOriginEvidence caps how many of the origin's own lines a hypothesis cites.
const maxOriginEvidence = 5

// MockProvider is a deterministic, rule-based stand-in for an LLM. It lets
// anyone run the whole pipeline without an API key, and makes scenario
// tests reproducible. It applies the deterministic hint from design.md:
//
//  1. Per followed request, take the first error of its error chain.
//  2. Blame rule: if that error's text names a service it calls (call
//     graph), the callee is the suspected origin; otherwise the first
//     error's own service is. This handles a root cause that logs no
//     error (scenario A: payment-service only sleeps; order-service's
//     error says "payment-service unreachable").
//  3. Confidence: HIGH if the origin logged an error in the request,
//     MEDIUM if it logged something else, LOW if it logged nothing.
type MockProvider struct {
	graph CallGraph
}

func NewMockProvider(graph CallGraph) *MockProvider {
	return &MockProvider{graph: graph}
}

func (m *MockProvider) Name() string  { return "mock" }
func (m *MockProvider) Model() string { return "heuristic-v1" }

// suspect is one hypothesis under construction.
type suspect struct {
	service    string
	request    RequestTimeline
	first      FirstError // the request's first error
	blamed     bool       // origin was named in the first error, not its source
	own        []Event    // the origin's events in this request
	confidence model.Confidence
	kind       failureKind
}

func (m *MockProvider) Analyze(_ context.Context, in AnalysisInput) (*Analysis, error) {
	ids := make(map[string]string, len(in.Lines))
	for _, l := range in.Lines {
		ids[l.Event.key()] = l.ID
	}
	// "" for a line the context builder left out to fit the budget: such
	// a line was never sent, so it must not be cited.
	idOf := func(e Event) string { return ids[e.key()] }

	doc := model.NewReportDocument()

	// Keep only suspects with at least one line that was actually sent: a
	// hypothesis must cite evidence. A HIGH whose origin lines were all
	// left out by the budget drops to MEDIUM (it cannot show them).
	var suspects []suspect
	evidence := make(map[string][]string)
	for _, s := range m.suspects(in.Correlation) {
		ids := s.evidence(idOf)
		if len(ids) == 0 {
			continue
		}
		if s.confidence == model.ConfidenceHigh && !slices.ContainsFunc(s.own, func(e Event) bool {
			return slices.Contains(ids, idOf(e))
		}) {
			s.confidence = model.ConfidenceMedium
		}
		evidence[s.service] = ids
		suspects = append(suspects, s)
	}

	switch {
	case len(suspects) > 0:
		doc.Verdict = model.VerdictRootCauseIdentified
	case hasErrors(in.Correlation):
		doc.Verdict = model.VerdictInsufficientEvidence
	default:
		doc.Verdict = model.VerdictNoFailureDetected
	}

	affected := make(map[string]bool)
	for i, s := range suspects {
		doc.Hypotheses = append(doc.Hypotheses, model.Hypothesis{
			Rank:               i + 1,
			Title:              s.kind.title(s.service),
			OriginatingService: s.service,
			Confidence:         s.confidence,
			Reasoning:          s.reasoning(idOf),
			EvidenceIDs:        evidence[s.service],
		})
		affected[s.service] = true
		for _, fe := range s.request.ErrorChain {
			affected[fe.Service] = true
		}
		for _, r := range s.kind.remediation(s.service, s.first.Service) {
			if !slices.Contains(doc.Remediation, r) {
				doc.Remediation = append(doc.Remediation, r)
			}
		}
	}
	for svc := range affected {
		doc.AffectedServices = append(doc.AffectedServices, svc)
	}
	slices.Sort(doc.AffectedServices)

	if len(suspects) > 0 {
		// Narrate the top hypothesis' request: its warnings and errors.
		for _, e := range suspects[0].request.Events {
			if (e.Level == loki.LevelError || e.Level == "WARN") && idOf(e) != "" && len(doc.Timeline) < maxTimelineLen {
				doc.Timeline = append(doc.Timeline, model.TimelineItem{
					LogID: idOf(e), Description: e.Service + ": " + describe(e),
				})
			}
		}
	}

	doc.Summary = summary(doc.Verdict, suspects, in)
	doc.Uncertainties = uncertainties(suspects, in, idOf)
	doc.Uncertainties = doc.Uncertainties[:min(len(doc.Uncertainties), maxUncertainty)]
	doc.Remediation = doc.Remediation[:min(len(doc.Remediation), maxRemediation)]

	out, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("mock: encode report: %w", err)
	}
	return &Analysis{Output: string(out)}, nil
}

// suspects applies the rules to each followed request, best-ranked
// request first, one hypothesis per distinct origin.
func (m *MockProvider) suspects(c Correlation) []suspect {
	var out []suspect
	seen := make(map[string]bool)
	for _, rt := range c.Requests {
		if len(rt.ErrorChain) == 0 {
			continue
		}
		first := rt.ErrorChain[0]
		s := suspect{service: first.Service, request: rt, first: first}
		if callee := m.namedCallee(first); callee != "" {
			s.service, s.blamed = callee, true
		}
		if seen[s.service] {
			continue
		}
		seen[s.service] = true

		for _, e := range rt.Events {
			if e.Service == s.service {
				s.own = append(s.own, e)
			}
		}
		switch {
		case slices.ContainsFunc(s.own, func(e Event) bool { return e.Level == loki.LevelError }):
			s.confidence = model.ConfidenceHigh
		case len(s.own) > 0:
			s.confidence = model.ConfidenceMedium
		default:
			s.confidence = model.ConfidenceLow
		}
		s.kind = classify(first.Event)
		out = append(out, s)
	}
	return out
}

// namedCallee returns the first service called by fe's service whose name
// appears in fe's error text, or "".
func (m *MockProvider) namedCallee(fe FirstError) string {
	text := errorText(fe.Event)
	for _, callee := range m.graph[fe.Service] {
		if strings.Contains(text, callee) {
			return callee
		}
	}
	return ""
}

func (s suspect) evidence(idOf func(Event) string) []string {
	var ids []string
	if id := idOf(s.first.Event); id != "" {
		ids = append(ids, id)
	}
	// The origin's own warnings and errors first; else its last line.
	var picked []Event
	for _, e := range s.own {
		if e.Level == loki.LevelError || e.Level == "WARN" {
			picked = append(picked, e)
		}
	}
	if len(picked) == 0 && len(s.own) > 0 {
		picked = s.own[len(s.own)-1:]
	}
	for _, e := range picked[:min(len(picked), maxOriginEvidence)] {
		if id := idOf(e); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s suspect) reasoning(idOf func(Event) string) string {
	f := s.first
	var b strings.Builder
	fmt.Fprintf(&b, "The first error of request %s is in %s (%s: %q).",
		s.request.RequestID, f.Service, idOf(f.Event), describe(f.Event))
	if s.blamed {
		fmt.Fprintf(&b, " Its error names %s, a service %s calls.", s.service, f.Service)
		switch s.confidence {
		case model.ConfidenceHigh:
			fmt.Fprintf(&b, " %s also logged its own error for this request.", s.service)
		case model.ConfidenceMedium:
			fmt.Fprintf(&b, " %s logged no error for this request, but its lines show it was involved.", s.service)
		default:
			fmt.Fprintf(&b, " %s logged nothing for this request, so it is implicated only by the caller's message.", s.service)
		}
	}
	if rest := chainAfter(s.request.ErrorChain, f.Service); len(rest) > 0 {
		fmt.Fprintf(&b, " Errors followed in %s, consistent with the failure propagating to callers.",
			strings.Join(rest, ", "))
	}
	return b.String()
}

func chainAfter(chain []FirstError, first string) []string {
	var out []string
	for _, fe := range chain {
		if fe.Service != first {
			out = append(out, fe.Service)
		}
	}
	return out
}

func summary(v model.Verdict, suspects []suspect, in AnalysisInput) string {
	switch v {
	case model.VerdictRootCauseIdentified:
		s := suspects[0]
		return fmt.Sprintf("Most likely root cause: %s (confidence %s), first seen in request %s at %s.",
			s.kind.title(s.service), s.confidence, s.request.RequestID,
			s.first.Event.Time.Format(time.RFC3339))
	case model.VerdictInsufficientEvidence:
		return fmt.Sprintf("Error logs were found (%d outside any traced request), but none could be traced "+
			"to a request, so no root cause can be attributed.", len(in.Correlation.OtherErrors))
	default:
		return fmt.Sprintf("No error-level logs were found for %s in the incident window.",
			strings.Join(in.Incident.Services, ", "))
	}
}

func uncertainties(suspects []suspect, in AnalysisInput, idOf func(Event) string) []string {
	out := []string{}
	for _, c := range append(slices.Clone(in.Coverage.ErrorFetches), in.Coverage.TraceFetches...) {
		what := "error logs of " + c.Service
		if c.RequestID != "" {
			what = fmt.Sprintf("logs of %s for request %s", c.Service, c.RequestID)
		}
		if c.Error != "" {
			out = append(out, fmt.Sprintf("The %s could not be fully retrieved (%s).", what, c.Error))
		}
		if c.Truncated {
			out = append(out, fmt.Sprintf("The %s hit the line budget; later lines were not examined.", what))
		}
	}
	for _, s := range suspects {
		if s.blamed && s.confidence != model.ConfidenceHigh {
			out = append(out, fmt.Sprintf("%s logged no error for request %s; it is implicated by %s's error message.",
				s.service, s.request.RequestID, s.first.Service))
		}
	}
	if n := len(in.Correlation.OtherErrors); n > 0 {
		msg := fmt.Sprintf("%d error line(s) outside the investigated requests were present", n)
		if id := idOf(in.Correlation.OtherErrors[0]); id != "" {
			msg += " (first: " + id + ")"
		}
		out = append(out, msg+".")
	}
	if s := in.Context; s.Dropped > 0 {
		out = append(out, fmt.Sprintf("%d of %d log lines were left out of the analysis to fit the size budget.", s.Dropped, s.Lines))
	}
	if d := in.Coverage.Discovery; d != nil && len(d.Candidates) > len(in.Correlation.Requests) {
		out = append(out, fmt.Sprintf("Request IDs were discovered from error logs; %d of %d candidate requests were investigated.",
			len(in.Correlation.Requests), len(d.Candidates)))
	}
	if len(suspects) > 0 {
		out = append(out, "Cross-service ordering assumes synchronized clocks.")
	}
	return out
}

func hasErrors(c Correlation) bool {
	if len(c.OtherErrors) > 0 {
		return true
	}
	for _, rt := range c.Requests {
		if len(rt.ErrorChain) > 0 {
			return true
		}
	}
	return false
}

// errorText is what the blame rule and classifier read: the message plus
// the error-ish fields.
func errorText(e Event) string {
	parts := []string{e.Msg}
	for _, a := range e.Attrs {
		switch a.Key {
		case "error", "err", "reason", "panic":
			parts = append(parts, a.Value)
		}
	}
	return strings.Join(parts, " ")
}

// describe is a short human description of an event: msg plus its error.
func describe(e Event) string {
	for _, a := range e.Attrs {
		if a.Key == "error" || a.Key == "reason" {
			return e.Msg + ": " + a.Value
		}
	}
	return e.Msg
}

// failureKind drives the hypothesis title and remediation templates.
type failureKind int

const (
	kindGeneric failureKind = iota
	kindTimeout
	kindServerError
	kindBadResponse
	kindPanic
)

func classify(e Event) failureKind {
	t := strings.ToLower(errorText(e))
	switch {
	case strings.Contains(t, "panic"):
		return kindPanic
	case strings.Contains(t, "deadline exceeded"), strings.Contains(t, "timeout"), strings.Contains(t, "timed out"):
		return kindTimeout
	case strings.Contains(t, "bad response"), strings.Contains(t, "invalid character"), strings.Contains(t, "malformed"):
		return kindBadResponse
	case strings.Contains(t, "returned 5"), strings.Contains(t, "status 5"):
		return kindServerError
	default:
		return kindGeneric
	}
}

func (k failureKind) title(svc string) string {
	switch k {
	case kindTimeout:
		return svc + " did not respond in time"
	case kindServerError:
		return svc + " returned server errors"
	case kindBadResponse:
		return svc + " returned a malformed response"
	case kindPanic:
		return svc + " panicked while handling the request"
	default:
		return svc + " failed while handling the request"
	}
}

func (k failureKind) remediation(origin, caller string) []string {
	switch k {
	case kindTimeout:
		return []string{
			fmt.Sprintf("Check %s latency, saturation and dependencies at the time of the incident.", origin),
			fmt.Sprintf("Review %s's timeout and retry policy for calls to %s.", caller, origin),
		}
	case kindServerError:
		return []string{fmt.Sprintf("Inspect %s's failing operation and recent deploys or config changes.", origin)}
	case kindBadResponse:
		return []string{fmt.Sprintf("Check %s's response serialization and any API contract change with %s.", origin, caller)}
	case kindPanic:
		return []string{fmt.Sprintf("Fix the panic in %s and add a regression test for the failing input.", origin)}
	default:
		return []string{fmt.Sprintf("Investigate %s's failing operation around the first error.", origin)}
	}
}
