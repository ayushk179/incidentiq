package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/model"
)

// scenarioAInput is the real context of scenario A:
// L001 order INFO, L002 payment INFO, L003 payment WARN, L004 order ERROR.
func scenarioAInput(t *testing.T) AnalysisInput {
	t.Helper()
	return build(t, ContextConfig{}, evidenceFor(scenarios["A payment timeout"]))
}

func validDoc() model.ReportDocument {
	return model.ReportDocument{
		Verdict: model.VerdictRootCauseIdentified,
		Summary: "payment-service stopped responding",
		Hypotheses: []model.Hypothesis{{
			Rank: 1, Title: "payment-service timed out", OriginatingService: "payment-service",
			Confidence: model.ConfidenceMedium, Reasoning: "order-service's error names it",
			EvidenceIDs: []string{"L004", "L003"},
		}},
		Timeline:         []model.TimelineItem{{LogID: "L003", Description: "payment sleeps"}},
		AffectedServices: []string{"order-service", "payment-service"},
		Remediation:      []string{"check payment-service latency"},
		Uncertainties:    []string{},
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	withoutErrors := func(in *AnalysisInput) { // keep only the non-ERROR lines
		in.Lines = slices.DeleteFunc(slices.Clone(in.Lines), func(l Line) bool { return l.Event.Level == "ERROR" })
	}
	tests := []struct {
		name   string
		mutate func(*model.ReportDocument)
		input  func(*AnalysisInput) // optional change to the context
		want   []string             // "field: issue substring", all and only these
	}{
		{name: "valid", mutate: func(*model.ReportDocument) {}},
		{name: "HIGH citing its own line", mutate: func(d *model.ReportDocument) {
			d.Hypotheses[0].Confidence = model.ConfidenceHigh
		}},
		{name: "insufficient evidence without hypotheses", mutate: func(d *model.ReportDocument) {
			d.Verdict, d.Hypotheses = model.VerdictInsufficientEvidence, nil
		}},
		{name: "no failure when the context has no errors", input: withoutErrors, mutate: func(d *model.ReportDocument) {
			d.Verdict, d.Hypotheses, d.Timeline = model.VerdictNoFailureDetected, nil, nil
		}},

		{name: "unknown verdict", mutate: func(d *model.ReportDocument) { d.Verdict = "PROBABLY_FINE" },
			want: []string{`verdict: "PROBABLY_FINE" is not one of`}},
		{name: "empty summary", mutate: func(d *model.ReportDocument) { d.Summary = "  " },
			want: []string{"summary: is required"}},
		{name: "huge summary", mutate: func(d *model.ReportDocument) { d.Summary = strings.Repeat("x", 2001) },
			want: []string{"summary: is 2001 characters; the limit is 2000"}},
		{name: "root cause without hypotheses", mutate: func(d *model.ReportDocument) { d.Hypotheses = nil },
			want: []string{"hypotheses: ROOT_CAUSE_IDENTIFIED needs at least one hypothesis"}},
		{name: "no failure despite ERROR lines", mutate: func(d *model.ReportDocument) { d.Verdict = model.VerdictNoFailureDetected },
			want: []string{"verdict: NO_FAILURE_DETECTED is not allowed", "hypotheses: must be empty"}},
		{name: "invented line ID", mutate: func(d *model.ReportDocument) { d.Hypotheses[0].EvidenceIDs[1] = "L999" },
			want: []string{`hypotheses[0].evidenceIds[1]: "L999" is not a line ID`}},
		{name: "citing a line the budget left out", mutate: func(d *model.ReportDocument) { d.Hypotheses[0].EvidenceIDs = []string{"L002"} },
			input: func(in *AnalysisInput) { in.Lines = slices.Clone(in.Lines[2:]) },
			want:  []string{`hypotheses[0].evidenceIds[0]: "L002" is not a line ID`}},
		{name: "no evidence", mutate: func(d *model.ReportDocument) { d.Hypotheses[0].EvidenceIDs = nil },
			want: []string{"hypotheses[0].evidenceIds: must cite at least one line ID"}},
		{name: "origin outside the incident", mutate: func(d *model.ReportDocument) { d.Hypotheses[0].OriginatingService = "billing-service" },
			want: []string{`hypotheses[0].originatingService: "billing-service" is not one of the incident's services`}},
		{name: "bad confidence", mutate: func(d *model.ReportDocument) { d.Hypotheses[0].Confidence = "CERTAIN" },
			want: []string{`hypotheses[0].confidence: "CERTAIN" is not one of HIGH, MEDIUM, LOW`}},
		{name: "HIGH citing only the caller", mutate: func(d *model.ReportDocument) {
			d.Hypotheses[0].Confidence = model.ConfidenceHigh
			d.Hypotheses[0].EvidenceIDs = []string{"L004"}
		}, want: []string{"hypotheses[0].confidence: HIGH needs at least one cited line from payment-service itself"}},
		{name: "rank out of order", mutate: func(d *model.ReportDocument) { d.Hypotheses[0].Rank = 2 },
			want: []string{"hypotheses[0].rank: is 2"}},
		{name: "missing title and reasoning", mutate: func(d *model.ReportDocument) { d.Hypotheses[0].Title, d.Hypotheses[0].Reasoning = "", "" },
			want: []string{"hypotheses[0].title: is required", "hypotheses[0].reasoning: is required"}},
		{name: "too many hypotheses", mutate: func(d *model.ReportDocument) {
			for i := 2; i <= 4; i++ {
				h := d.Hypotheses[0]
				h.Rank = i
				d.Hypotheses = append(d.Hypotheses, h)
			}
		}, want: []string{"hypotheses: has 4 items; the limit is 3"}},
		{name: "timeline cites an unknown line", mutate: func(d *model.ReportDocument) { d.Timeline[0].LogID = "L0003" },
			want: []string{`timeline[0].logId: "L0003" is not a line ID`}},
		{name: "too much remediation", mutate: func(d *model.ReportDocument) {
			d.Remediation = slices.Repeat([]string{"restart it"}, 11)
		}, want: []string{"remediation: has 11 items; the limit is 10"}},
		{name: "empty list item", mutate: func(d *model.ReportDocument) { d.Uncertainties = []string{""} },
			want: []string{"uncertainties[0]: is required"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := scenarioAInput(t)
			if tt.input != nil {
				tt.input(&in)
			}
			doc := validDoc()
			tt.mutate(&doc)

			var got []string
			for _, p := range Validate(doc, in) {
				got = append(got, p.String())
			}
			if len(got) != len(tt.want) {
				t.Fatalf("problems:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(tt.want, "\n  "))
			}
			for i, w := range tt.want {
				if !strings.HasPrefix(got[i], w) {
					t.Errorf("problem %d = %q, want prefix %q", i, got[i], w)
				}
			}
		})
	}
}

func TestParseReport(t *testing.T) {
	t.Parallel()
	good, _ := json.Marshal(validDoc())
	tests := []struct {
		name    string
		raw     string
		problem string // substring; "" means it parses
	}{
		{"plain", string(good), ""},
		{"fenced", "```json\n" + string(good) + "\n```", ""},
		{"fence without language", "```\n" + string(good) + "```\n", ""},
		{"surrounding whitespace", "\n  " + string(good) + "\n", ""},
		{"unknown fields ignored", `{"verdict":"INSUFFICIENT_EVIDENCE","summary":"s","notes":"extra"}`, ""},
		{"empty", "  ", "the answer is empty"},
		{"prose", "The root cause is payment-service.", "not a valid report JSON object"},
		{"wrong type", `{"verdict":"ROOT_CAUSE_IDENTIFIED","hypotheses":[{"rank":"1"}]}`, "cannot unmarshal string"},
		{"trailing text", string(good) + "\nHope this helps!", "content after the JSON object"},
		{"two objects", string(good) + string(good), "content after the JSON object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, problems := ParseReport(tt.raw)
			switch {
			case tt.problem == "" && len(problems) > 0:
				t.Errorf("unexpected problems: %v", problems)
			case tt.problem != "" && (len(problems) != 1 || !strings.Contains(problems[0].Issue, tt.problem)):
				t.Errorf("problems = %v, want one containing %q", problems, tt.problem)
			}
		})
	}

	// Explicit nulls come back as empty lists, so the stored JSON has [].
	doc, problems := ParseReport(`{"verdict":"INSUFFICIENT_EVIDENCE","summary":"s","hypotheses":null,"remediation":null}`)
	if len(problems) > 0 || doc.Hypotheses == nil || doc.Remediation == nil || doc.Timeline == nil {
		t.Errorf("nulls not normalized: %+v %v", doc, problems)
	}
}

func TestRepairPrompt(t *testing.T) {
	t.Parallel()
	got := RepairPrompt([]Problem{{"hypotheses[0].evidenceIds[0]", `"L999" is not a line ID shown in <evidence>`}, {"", "the answer is empty"}})
	for _, want := range []string{"failed validation", `- hypotheses[0].evidenceIds[0]: "L999"`, "- the answer is empty", "Return the complete corrected JSON"} {
		if !strings.Contains(got, want) {
			t.Errorf("repair prompt lacks %q:\n%s", want, got)
		}
	}
	if s := summarizeProblems(slices.Repeat([]Problem{{"f", "bad"}}, 5)); s != "f: bad; f: bad; f: bad; and 2 more" {
		t.Errorf("summary = %q", s)
	}
}

// ---- repair loop ----

// scriptedProvider answers with fixed outputs, one per call, and records
// what it was asked.
type scriptedProvider struct {
	outputs []string
	err     error
	calls   []AnalysisInput
}

func (s *scriptedProvider) Name() string  { return "scripted" }
func (s *scriptedProvider) Model() string { return "v0" }
func (s *scriptedProvider) Analyze(_ context.Context, in AnalysisInput) (*Analysis, error) {
	s.calls = append(s.calls, in)
	if s.err != nil {
		return nil, s.err
	}
	prompt, completion := 100, 20
	return &Analysis{Output: s.outputs[len(s.calls)-1], PromptTokens: &prompt, CompletionTokens: &completion}, nil
}

// For scenarioB() through the fake querier, L001 always exists.
const (
	goodOutput = `{"verdict":"ROOT_CAUSE_IDENTIFIED","summary":"inventory failed",
		"hypotheses":[{"rank":1,"title":"inventory out of stock","originatingService":"inventory-service",
		"confidence":"MEDIUM","reasoning":"r","evidenceIds":["L001"]}],
		"timeline":[],"affectedServices":["inventory-service"],"remediation":[],"uncertainties":[]}`
	badOutput = "```json\n" + `{"verdict":"ROOT_CAUSE_IDENTIFIED","summary":"inventory failed",
		"hypotheses":[{"rank":1,"title":"t","originatingService":"inventory-service",
		"confidence":"MEDIUM","reasoning":"r","evidenceIds":["L999"]}]}` + "\n```"
)

func runScripted(t *testing.T, p *scriptedProvider) (*model.InvestigationReport, error) {
	t.Helper()
	proc := NewProcessor(NewFetcher(&fakeQuerier{logs: scenarioB()}, FetchConfig{}),
		newCorrelator(), newBuilder(ContextConfig{}), p, discardLogger)
	return proc.Process(context.Background(), &model.Incident{Services: services, WindowStart: t0, WindowEnd: t0.Add(time.Hour)})
}

func TestProcessorRepairs(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{outputs: []string{badOutput, goodOutput}}
	rep, err := runScripted(t, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.calls) != 2 || p.calls[0].Repair != nil {
		t.Fatalf("calls = %d, first repair = %v", len(p.calls), p.calls[0].Repair)
	}
	r := p.calls[1].Repair
	if r == nil || r.Previous != badOutput || len(r.Problems) != 1 || !strings.Contains(r.Problems[0].String(), `"L999"`) {
		t.Errorf("second call's repair = %+v", r)
	}
	if rep.Verdict != model.VerdictRootCauseIdentified || *rep.PromptTokens != 200 || *rep.CompletionTokens != 40 {
		t.Errorf("report = %s, tokens %d/%d (want summed 200/40)", rep.Verdict, *rep.PromptTokens, *rep.CompletionTokens)
	}
	for _, want := range []string{`"validation":{"attempts":2,"firstProblems":[{"field":"hypotheses[0].evidenceIds[0]"`} {
		if !strings.Contains(string(rep.LogCoverage), want) {
			t.Errorf("log_coverage lacks %s:\n%s", want, rep.LogCoverage)
		}
	}
	// The stored report is the parsed, re-encoded document: no fence, lists as [].
	if strings.Contains(string(rep.Report), "```") || strings.Contains(string(rep.Report), "null") {
		t.Errorf("stored report not normalized: %s", rep.Report)
	}
}

func TestProcessorGivesUpAfterOneRepair(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{outputs: []string{badOutput, "I think it is inventory."}}
	_, err := runScripted(t, p)
	if !errors.Is(err, ErrInvalidOutput) || len(p.calls) != 2 {
		t.Fatalf("err = %v after %d calls, want ErrInvalidOutput after 2", err, len(p.calls))
	}
	if !strings.Contains(err.Error(), "not a valid report JSON object") {
		t.Errorf("error should carry the last problems for last_error: %v", err)
	}
}

func TestProcessorAcceptsFirstValidAnswer(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{outputs: []string{goodOutput}}
	rep, err := runScripted(t, p)
	if err != nil || len(p.calls) != 1 {
		t.Fatalf("err = %v, calls = %d", err, len(p.calls))
	}
	if !strings.Contains(string(rep.LogCoverage), `"validation":{"attempts":1}`) {
		t.Errorf("log_coverage = %s", rep.LogCoverage)
	}
}

func TestProcessorProviderError(t *testing.T) {
	t.Parallel()
	boom := fmt.Errorf("gemini: HTTP 503")
	_, err := runScripted(t, &scriptedProvider{err: boom})
	if !errors.Is(err, boom) || errors.Is(err, ErrInvalidOutput) {
		t.Errorf("err = %v, want the provider's error (not a validation failure)", err)
	}
}

type recordingObserver struct {
	stages   []string
	calls    []string // provider/outcome
	tokens   [2]int
	baseline string
}

func (r *recordingObserver) Stage(stage string, _ time.Duration) { r.stages = append(r.stages, stage) }
func (r *recordingObserver) LLMCall(provider, outcome string, _ time.Duration) {
	r.calls = append(r.calls, provider+"/"+outcome)
}
func (r *recordingObserver) Baseline(status string) { r.baseline = status }
func (r *recordingObserver) LLMTokens(_ string, prompt, completion int) {
	r.tokens[0] += prompt
	r.tokens[1] += completion
}

func TestProcessorObserver(t *testing.T) {
	t.Parallel()
	run := func(p Provider) *recordingObserver {
		obs := &recordingObserver{}
		proc := NewProcessor(NewFetcher(&fakeQuerier{logs: scenarioB()}, FetchConfig{}),
			newCorrelator(), newBuilder(ContextConfig{}), p, discardLogger).WithObserver(obs)
		_, _ = proc.Process(context.Background(), &model.Incident{Services: services, WindowStart: t0, WindowEnd: t0.Add(time.Hour)})
		return obs
	}

	// Answer, repair: two calls (no HTTP records: counted once each), tokens summed.
	obs := run(&scriptedProvider{outputs: []string{badOutput, goodOutput}})
	if strings.Join(obs.stages, ",") != "fetch,correlate,context,llm" {
		t.Errorf("stages = %v", obs.stages)
	}
	if strings.Join(obs.calls, ",") != "scripted/ok,scripted/ok" || obs.tokens != [2]int{200, 40} {
		t.Errorf("calls = %v, tokens = %v", obs.calls, obs.tokens)
	}

	// A failed analysis reports each HTTP request it made, with its outcome.
	failing := &scriptedProvider{err: &CallsError{Err: errors.New("quota"),
		Calls: []ProviderCall{{Outcome: "http_503"}, {Outcome: "quota_day"}}}}
	if got := strings.Join(run(failing).calls, ","); got != "scripted/http_503,scripted/quota_day" {
		t.Errorf("failed calls = %s", got)
	}
	if got := strings.Join(run(&scriptedProvider{err: errors.New("x")}).calls, ","); got != "scripted/error" {
		t.Errorf("plain error = %s", got)
	}
}

// The model cannot supply evidence lines: they are filled from the lines
// that were really sent, after validation.
func TestParseReportIgnoresModelEvidence(t *testing.T) {
	t.Parallel()
	doc, problems := ParseReport(`{"verdict":"INSUFFICIENT_EVIDENCE","summary":"s",
		"evidence":[{"id":"L001","service":"x","line":"made up"}]}`)
	if len(problems) != 0 || doc.Evidence != nil {
		t.Errorf("evidence = %+v, problems %v: want none taken from the answer", doc.Evidence, problems)
	}
}
