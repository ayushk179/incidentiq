package investigation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/model"
)

// Limits on a report, so a runaway model cannot flood the database or API.
const (
	maxHypotheses   = 3
	maxTextLen      = 2000 // any single string
	maxRemediation  = 10
	maxUncertainty  = 20
	maxTimelineLen  = 50
	maxAffected     = 20
	maxProblemsShow = 3 // in the error stored as last_error
)

// ErrInvalidOutput means the provider's answer still failed validation
// after the repair attempt.
var ErrInvalidOutput = errors.New("provider output failed validation")

// Problem is one reason a report was rejected, phrased so that the model
// can fix it: the JSON path of the field and what is wrong with it.
type Problem struct {
	Field string `json:"field"`
	Issue string `json:"issue"`
}

func (p Problem) String() string {
	if p.Field == "" {
		return p.Issue
	}
	return p.Field + ": " + p.Issue
}

// ParseReport decodes a provider's raw answer. A surrounding Markdown code
// fence is removed (models add one often enough). Unknown fields are
// ignored; wrong types, trailing content and non-JSON are problems.
func ParseReport(raw string) (model.ReportDocument, []Problem) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if _, rest, ok := strings.Cut(s, "\n"); ok { // drop "```json"
			s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "```"))
		}
	}
	doc := model.NewReportDocument()
	if s == "" {
		return doc, []Problem{{Issue: "the answer is empty; return one JSON object"}}
	}
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(&doc); err != nil {
		return doc, []Problem{{Issue: "the answer is not a valid report JSON object: " + err.Error()}}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return doc, []Problem{{Issue: "the answer has content after the JSON object; return only the object"}}
	}
	// An explicit null decodes as a nil slice; store [] like the contract says.
	for _, p := range []*[]string{&doc.AffectedServices, &doc.Remediation, &doc.Uncertainties} {
		if *p == nil {
			*p = []string{}
		}
	}
	if doc.Hypotheses == nil {
		doc.Hypotheses = []model.Hypothesis{}
	}
	if doc.Timeline == nil {
		doc.Timeline = []model.TimelineItem{}
	}
	doc.Evidence = nil // ours to fill from the real lines, never the model's
	return doc, nil
}

// Validate checks a report against the contract and the evidence it was
// given. It is pure, never changes the report, and returns every problem
// found (not just the first) so that one repair can fix them all.
func Validate(doc model.ReportDocument, in AnalysisInput) []Problem {
	var ps []Problem
	add := func(field, format string, args ...any) {
		ps = append(ps, Problem{Field: field, Issue: fmt.Sprintf(format, args...)})
	}
	text := func(field, v string) {
		switch {
		case strings.TrimSpace(v) == "":
			add(field, "is required")
		case len(v) > maxTextLen:
			add(field, "is %d characters; the limit is %d", len(v), maxTextLen)
		}
	}
	list := func(field string, vs []string, limit int) {
		if len(vs) > limit {
			add(field, "has %d items; the limit is %d", len(vs), limit)
		}
		for i, v := range vs {
			text(fmt.Sprintf("%s[%d]", field, i), v)
		}
	}

	lineService := make(map[string]string, len(in.Lines)) // ID -> service
	errorsInContext := false
	for _, l := range in.Lines {
		lineService[l.ID] = l.Event.Service
		errorsInContext = errorsInContext || l.Event.Level == loki.LevelError
	}
	var services []string
	if in.Incident != nil {
		services = in.Incident.Services
	}

	switch doc.Verdict {
	case model.VerdictRootCauseIdentified:
		if len(doc.Hypotheses) == 0 {
			add("hypotheses", "ROOT_CAUSE_IDENTIFIED needs at least one hypothesis")
		}
	case model.VerdictNoFailureDetected:
		if errorsInContext {
			add("verdict", "NO_FAILURE_DETECTED is not allowed: the evidence contains ERROR lines")
		}
		if len(doc.Hypotheses) > 0 {
			add("hypotheses", "must be empty when the verdict is NO_FAILURE_DETECTED")
		}
	case model.VerdictInsufficientEvidence:
	default:
		add("verdict", "%q is not one of ROOT_CAUSE_IDENTIFIED, INSUFFICIENT_EVIDENCE, NO_FAILURE_DETECTED", doc.Verdict)
	}
	text("summary", doc.Summary)

	if len(doc.Hypotheses) > maxHypotheses {
		add("hypotheses", "has %d items; the limit is %d", len(doc.Hypotheses), maxHypotheses)
	}
	for i, h := range doc.Hypotheses {
		f := fmt.Sprintf("hypotheses[%d]", i)
		if h.Rank != i+1 {
			add(f+".rank", "is %d; ranks must be 1, 2, 3 in order", h.Rank)
		}
		text(f+".title", h.Title)
		text(f+".reasoning", h.Reasoning)
		if !slices.Contains(services, h.OriginatingService) {
			add(f+".originatingService", "%q is not one of the incident's services (%s)",
				h.OriginatingService, strings.Join(services, ", "))
		}
		switch h.Confidence {
		case model.ConfidenceHigh, model.ConfidenceMedium, model.ConfidenceLow:
		default:
			add(f+".confidence", "%q is not one of HIGH, MEDIUM, LOW", h.Confidence)
		}
		if len(h.EvidenceIDs) == 0 {
			add(f+".evidenceIds", "must cite at least one line ID")
		}
		ownLine := false
		for j, id := range h.EvidenceIDs {
			svc, ok := lineService[id]
			if !ok {
				add(fmt.Sprintf("%s.evidenceIds[%d]", f, j), "%q is not a line ID shown in <evidence>", id)
			}
			ownLine = ownLine || (ok && svc == h.OriginatingService)
		}
		if h.Confidence == model.ConfidenceHigh && len(h.EvidenceIDs) > 0 && !ownLine {
			add(f+".confidence", "HIGH needs at least one cited line from %s itself; cite one or lower the confidence",
				h.OriginatingService)
		}
	}

	if len(doc.Timeline) > maxTimelineLen {
		add("timeline", "has %d items; the limit is %d", len(doc.Timeline), maxTimelineLen)
	}
	for i, t := range doc.Timeline {
		f := fmt.Sprintf("timeline[%d]", i)
		if _, ok := lineService[t.LogID]; !ok {
			add(f+".logId", "%q is not a line ID shown in <evidence>", t.LogID)
		}
		text(f+".description", t.Description)
	}

	list("affectedServices", doc.AffectedServices, maxAffected)
	list("remediation", doc.Remediation, maxRemediation)
	list("uncertainties", doc.Uncertainties, maxUncertainty)
	return ps
}

// RepairPrompt is the follow-up message after a rejected answer. Every LLM
// provider sends it after its previous answer.
func RepairPrompt(problems []Problem) string {
	var b strings.Builder
	b.WriteString("Your previous answer failed validation:\n")
	for _, p := range problems {
		b.WriteString("- " + p.String() + "\n")
	}
	b.WriteString("Return the complete corrected JSON object and nothing else. " +
		"Cite only line IDs shown in <evidence>.")
	return b.String()
}

// summarizeProblems is the short form stored in last_error.
func summarizeProblems(ps []Problem) string {
	parts := make([]string, 0, maxProblemsShow)
	for _, p := range ps[:min(len(ps), maxProblemsShow)] {
		parts = append(parts, p.String())
	}
	s := strings.Join(parts, "; ")
	if extra := len(ps) - maxProblemsShow; extra > 0 {
		s += fmt.Sprintf("; and %d more", extra)
	}
	return s
}
