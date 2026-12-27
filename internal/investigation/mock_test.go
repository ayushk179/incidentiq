package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/model"
)

// logAt builds a JSON line like the demo services write, at base+ms.
func logAt(ms int, level, msg, reqID string, attrs ...string) loki.Entry {
	at := ts("2026-12-25T12:00:00Z").Add(time.Duration(ms) * time.Millisecond)
	line := fmt.Sprintf(`{"time":%q,"level":%q,"msg":%q,"request_id":%q`, at.Format(time.RFC3339Nano), level, msg, reqID)
	for i := 0; i+1 < len(attrs); i += 2 {
		line += fmt.Sprintf(`,%q:%q`, attrs[i], attrs[i+1])
	}
	return entry(at, level, line+"}")
}

// scenario is one request's lines per service, plus unrelated error lines.
type scenario struct {
	reqID string
	lines map[string][]loki.Entry
	other map[string][]loki.Entry // error lines outside the request
}

// The real A-E log lines (dev Loki, 2026-12-25), trimmed to what matters.
var scenarios = map[string]scenario{
	"A payment timeout": {reqID: "req-A", lines: map[string][]loki.Entry{
		"order-service": {
			logAt(0, "INFO", "received order", "req-A"),
			logAt(5005, "ERROR", "payment failed", "req-A", "error",
				`payment-service unreachable: Post "http://payment-service:8082/payment": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`),
		},
		"payment-service": {
			logAt(2, "INFO", "processing payment", "req-A"),
			logAt(3, "WARN", "timeout mode active, sleeping", "req-A"),
		},
	}},
	"B inventory 500": {reqID: "req-B", lines: map[string][]loki.Entry{
		"order-service": {
			logAt(0, "INFO", "received order", "req-B"),
			logAt(19, "ERROR", "inventory reservation failed", "req-B", "error", "inventory-service returned 500"),
		},
		"payment-service":   {logAt(14, "INFO", "processing payment", "req-B")},
		"inventory-service": {logAt(17, "INFO", "reserving inventory", "req-B"), logAt(18, "ERROR", "inventory unavailable", "req-B", "reason", "simulated out-of-stock")},
	}},
	"C payment bad JSON": {reqID: "req-C", lines: map[string][]loki.Entry{
		"order-service": {
			logAt(0, "INFO", "received order", "req-C"),
			logAt(2, "ERROR", "payment failed", "req-C", "error", "payment-service bad response body: invalid character 'o' in literal null (expecting 'u')"),
		},
		"payment-service": {logAt(1, "INFO", "processing payment", "req-C"), logAt(1, "WARN", "returning malformed response body", "req-C")},
	}},
	"D payment declines": {reqID: "req-D", lines: map[string][]loki.Entry{
		"order-service": {
			logAt(0, "INFO", "received order", "req-D"),
			logAt(1, "ERROR", "payment failed", "req-D", "error", "payment-service returned 500"),
		},
		"payment-service": {logAt(0, "INFO", "processing payment", "req-D"), logAt(0, "ERROR", "payment declined", "req-D", "reason", "simulated decline")},
	}},
	"E order panic": {reqID: "req-E",
		lines: map[string][]loki.Entry{"order-service": {
			logAt(0, "INFO", "received order", "req-E"),
			logAt(1, "ERROR", "triggering panic for scenario E", "req-E"),
		}},
		// The demo's recovery middleware loses the request ID.
		other: map[string][]loki.Entry{"order-service": {logAt(2, "ERROR", "panic recovered", "", "panic", "scenario E: intentional panic")}},
	},
}

var discardLogger = slog.New(slog.DiscardHandler)

func newBuilder(cfg ContextConfig) *ContextBuilder { return NewContextBuilder(cfg, demoGraph) }

// evidenceFor turns a scenario into what Fetch would have returned.
func evidenceFor(sc scenario) *Evidence {
	ev := &Evidence{ErrorLines: map[string][]loki.Entry{}}
	if sc.reqID != "" {
		ev.RequestIDs = []string{sc.reqID}
	}
	for _, svc := range slices.Sorted(maps.Keys(sc.lines)) {
		var errs []loki.Entry
		for _, e := range sc.lines[svc] {
			if e.Labels["level"] == "ERROR" {
				errs = append(errs, e)
			}
		}
		ev.ErrorLines[svc] = errs
		ev.Traces = append(ev.Traces, Trace{Service: svc, RequestID: sc.reqID, Entries: sc.lines[svc]})
	}
	for svc, es := range sc.other {
		ev.ErrorLines[svc] = append(ev.ErrorLines[svc], es...)
	}
	return ev
}

// analyze runs the real correlator, numbering and mock provider.
func analyze(t *testing.T, ev *Evidence) (model.ReportDocument, []Line) {
	t.Helper()
	in := newBuilder(ContextConfig{}).Build(&model.Incident{Services: services}, newCorrelator().Correlate(ev), ev.Coverage)
	return mockReport(t, in), in.Lines
}

// mockReport runs the mock and checks its answer exactly as the processor
// does: every mock report must pass the validator.
func mockReport(t *testing.T, in AnalysisInput) model.ReportDocument {
	t.Helper()
	an, err := NewMockProvider(demoGraph).Analyze(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if an.PromptTokens != nil || an.CompletionTokens != nil {
		t.Error("mock must report no token usage")
	}
	doc, problems := ParseReport(an.Output)
	if len(problems) == 0 {
		problems = Validate(doc, in)
	}
	if len(problems) > 0 {
		t.Fatalf("mock produced an invalid report: %v\n%s", problems, an.Output)
	}
	return doc
}

// lineByID finds a cited line, failing the test if the ID was never supplied:
// the same rule the Phase 4 validator will enforce on real LLM output.
func lineByID(t *testing.T, lines []Line, id string) Line {
	t.Helper()
	for _, l := range lines {
		if l.ID == id {
			return l
		}
	}
	t.Fatalf("report cites %s, which is not a supplied line", id)
	return Line{}
}

func TestMockScenarios(t *testing.T) {
	t.Parallel()
	tests := []struct {
		scenario   string
		origin     string
		confidence model.Confidence
		title      string
		evidence   []string // messages of the cited lines, in order
		uncertain  string   // substring of some uncertainty; "" to skip
	}{
		{"A payment timeout", "payment-service", model.ConfidenceMedium, "payment-service did not respond in time",
			[]string{"payment failed", "timeout mode active, sleeping"}, "payment-service logged no error"},
		{"B inventory 500", "inventory-service", model.ConfidenceHigh, "inventory-service failed while handling the request",
			[]string{"inventory unavailable"}, ""},
		{"C payment bad JSON", "payment-service", model.ConfidenceMedium, "payment-service returned a malformed response",
			[]string{"payment failed", "returning malformed response body"}, "implicated by order-service's error message"},
		{"D payment declines", "payment-service", model.ConfidenceHigh, "payment-service failed while handling the request",
			[]string{"payment declined"}, ""},
		{"E order panic", "order-service", model.ConfidenceHigh, "order-service panicked while handling the request",
			[]string{"triggering panic for scenario E"}, "1 error line(s) outside the investigated requests"},
	}
	for _, tt := range tests {
		t.Run(tt.scenario, func(t *testing.T) {
			t.Parallel()
			doc, lines := analyze(t, evidenceFor(scenarios[tt.scenario]))

			if doc.Verdict != model.VerdictRootCauseIdentified || len(doc.Hypotheses) != 1 {
				t.Fatalf("verdict %s with %d hypotheses, want ROOT_CAUSE_IDENTIFIED with 1", doc.Verdict, len(doc.Hypotheses))
			}
			h := doc.Hypotheses[0]
			if h.OriginatingService != tt.origin || h.Confidence != tt.confidence || h.Title != tt.title || h.Rank != 1 {
				t.Errorf("hypothesis = %s/%s %q, want %s/%s %q", h.OriginatingService, h.Confidence, h.Title,
					tt.origin, tt.confidence, tt.title)
			}
			var cited []string
			for _, id := range h.EvidenceIDs {
				cited = append(cited, lineByID(t, lines, id).Event.Msg)
			}
			if !slices.Equal(cited, tt.evidence) {
				t.Errorf("evidence = %v, want %v", cited, tt.evidence)
			}
			for _, item := range doc.Timeline {
				lineByID(t, lines, item.LogID)
			}
			if !slices.Contains(doc.AffectedServices, tt.origin) || len(doc.Remediation) == 0 || h.Reasoning == "" {
				t.Errorf("incomplete report: %+v", doc)
			}
			if !strings.Contains(doc.Summary, tt.title) {
				t.Errorf("summary %q does not name the root cause", doc.Summary)
			}
			if tt.uncertain != "" && !slices.ContainsFunc(doc.Uncertainties, func(u string) bool {
				return strings.Contains(u, tt.uncertain)
			}) {
				t.Errorf("uncertainties %v lack %q", doc.Uncertainties, tt.uncertain)
			}
		})
	}
}

func TestMockVerdicts(t *testing.T) {
	t.Parallel()

	t.Run("no errors anywhere", func(t *testing.T) {
		t.Parallel()
		doc, _ := analyze(t, &Evidence{ErrorLines: map[string][]loki.Entry{"order-service": nil}})
		if doc.Verdict != model.VerdictNoFailureDetected || len(doc.Hypotheses) != 0 ||
			!strings.Contains(doc.Summary, "No error-level logs") {
			t.Errorf("got %s: %q", doc.Verdict, doc.Summary)
		}
	})

	t.Run("only errors without a request ID", func(t *testing.T) {
		t.Parallel()
		ev := &Evidence{ErrorLines: map[string][]loki.Entry{
			"payment-service": {entry(ts("2026-12-25T12:00:00Z"), "ERROR", "panic: listen tcp :8082: bind: address already in use")},
		}}
		doc, _ := analyze(t, ev)
		if doc.Verdict != model.VerdictInsufficientEvidence || len(doc.Hypotheses) != 0 {
			t.Errorf("got %s with %d hypotheses", doc.Verdict, len(doc.Hypotheses))
		}
	})

	t.Run("blamed callee that logged nothing is LOW", func(t *testing.T) {
		t.Parallel()
		sc := scenario{reqID: "r", lines: map[string][]loki.Entry{"order-service": {
			logAt(0, "ERROR", "payment failed", "r", "error", "payment-service unreachable: connection refused"),
		}}}
		doc, _ := analyze(t, evidenceFor(sc))
		if h := doc.Hypotheses[0]; h.OriginatingService != "payment-service" || h.Confidence != model.ConfidenceLow {
			t.Errorf("hypothesis = %s/%s, want payment-service/LOW", h.OriginatingService, h.Confidence)
		}
	})
}

func TestMockRanksOneHypothesisPerOrigin(t *testing.T) {
	t.Parallel()
	// Three followed requests: two blame payment, one blames inventory.
	ev := evidenceFor(scenarios["A payment timeout"])
	for _, name := range []string{"D payment declines", "B inventory 500"} {
		more := evidenceFor(scenarios[name])
		ev.RequestIDs = append(ev.RequestIDs, more.RequestIDs...)
		ev.Traces = append(ev.Traces, more.Traces...)
		for svc, es := range more.ErrorLines {
			ev.ErrorLines[svc] = append(ev.ErrorLines[svc], es...)
		}
	}
	doc, _ := analyze(t, ev)
	var got []string
	for _, h := range doc.Hypotheses {
		got = append(got, fmt.Sprintf("%d:%s", h.Rank, h.OriginatingService))
	}
	if want := []string{"1:payment-service", "2:inventory-service"}; !slices.Equal(got, want) {
		t.Errorf("hypotheses = %v, want %v (by request rank, one per origin)", got, want)
	}
}

func TestMockReportsCoverageGaps(t *testing.T) {
	t.Parallel()
	ev := evidenceFor(scenarios["B inventory 500"])
	ev.Coverage.TraceFetches = []FetchCoverage{
		{Service: "payment-service", RequestID: "req-B", Error: "loki: HTTP 503"},
		{Service: "order-service", RequestID: "req-B", Truncated: true},
	}
	doc, _ := analyze(t, ev)
	joined := strings.Join(doc.Uncertainties, "\n")
	for _, want := range []string{"payment-service for request req-B could not be fully retrieved (loki: HTTP 503)",
		"order-service for request req-B hit the line budget"} {
		if !strings.Contains(joined, want) {
			t.Errorf("uncertainties lack %q:\n%s", want, joined)
		}
	}
}

// The document must serialize with [] (never null) for list fields, matching
// the contract the API and the Phase 4 validator expect.
func TestMockReportJSONShape(t *testing.T) {
	t.Parallel()
	doc, _ := analyze(t, &Evidence{ErrorLines: map[string][]loki.Entry{}})
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "null") {
		t.Errorf("JSON contains null: %s", b)
	}
}

func TestAssignLineIDs(t *testing.T) {
	t.Parallel()
	c := newCorrelator().Correlate(evidenceFor(scenarios["E order panic"]))
	lines := AssignLineIDs(c)
	var got []string
	for _, l := range lines {
		got = append(got, l.ID+" "+l.Event.Msg)
	}
	want := []string{"L001 received order", "L002 triggering panic for scenario E", "L003 panic recovered"}
	if !slices.Equal(got, want) {
		t.Errorf("lines = %v, want %v (request timelines first, then other errors)", got, want)
	}
	if lineID(1000) != "L1000" {
		t.Errorf("lineID(1000) = %s", lineID(1000))
	}
}

// ---- Processor ----

func TestProcessorBuildsReport(t *testing.T) {
	t.Parallel()
	p := NewProcessor(
		NewFetcher(&fakeQuerier{logs: scenarioB()}, FetchConfig{}),
		newCorrelator(), newBuilder(ContextConfig{}), NewMockProvider(demoGraph), discardLogger,
	)
	rep, err := p.Process(context.Background(), &model.Incident{Services: services, WindowStart: t0, WindowEnd: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Verdict != model.VerdictRootCauseIdentified || rep.LLMProvider != "mock" || rep.LLMModel != "heuristic-v1" ||
		!slices.Contains(rep.AffectedServices, "inventory-service") || rep.Summary == "" {
		t.Errorf("report row = %+v", rep)
	}
	var doc model.ReportDocument
	if err := json.Unmarshal(rep.Report, &doc); err != nil || doc.Hypotheses[0].OriginatingService != "inventory-service" {
		t.Errorf("report JSON: %v %s", err, rep.Report)
	}
	for _, key := range []string{`"errorFetches"`, `"traceFetches"`, `"discovery"`, `"correlation":{"linesIn"`, `"context":{"lines"`} {
		if !strings.Contains(string(rep.LogCoverage), key) {
			t.Errorf("log_coverage lacks %s: %s", key, rep.LogCoverage)
		}
	}
}

func TestProcessorPassesFetchFailureUp(t *testing.T) {
	t.Parallel()
	q := &fakeQuerier{logs: scenarioB(), fail: func(loki.Query) error { return errors.New("loki down") }}
	p := NewProcessor(NewFetcher(q, FetchConfig{}), newCorrelator(), newBuilder(ContextConfig{}), NewMockProvider(demoGraph), discardLogger)
	_, err := p.Process(context.Background(), &model.Incident{Services: services, WindowStart: t0, WindowEnd: t0.Add(time.Hour)})
	if !errors.Is(err, ErrNoLogs) {
		t.Errorf("err = %v, want ErrNoLogs (so the worker retries)", err)
	}
}

// A blamed callee that logged its own error is HIGH, but only if that line
// was sent. If the budget left it out, the mock must not claim HIGH: the
// validator would reject a HIGH that cites no line of the origin itself.
func TestMockLowersHighWhenOriginLinesNotSent(t *testing.T) {
	t.Parallel()
	// Payment errors after order already gave up, beyond the 100ms near-tie
	// window, so order's error is first in the chain and names payment-service.
	sc := scenario{reqID: "r", lines: map[string][]loki.Entry{
		"order-service":   {logAt(0, "ERROR", "payment failed", "r", "error", "payment-service unreachable: context deadline exceeded")},
		"payment-service": {logAt(500, "ERROR", "db query failed", "r")},
	}}
	in := build(t, ContextConfig{}, evidenceFor(sc))
	doc := mockReport(t, in)
	if len(doc.Hypotheses) != 1 || doc.Hypotheses[0].OriginatingService != "payment-service" ||
		doc.Hypotheses[0].Confidence != model.ConfidenceHigh {
		t.Fatalf("with all lines: %+v, want payment-service/HIGH", doc.Hypotheses)
	}

	in.Lines = slices.DeleteFunc(slices.Clone(in.Lines), func(l Line) bool { return l.Event.Service == "payment-service" })
	doc = mockReport(t, in) // mockReport also runs the validator
	if len(doc.Hypotheses) != 1 || doc.Hypotheses[0].Confidence != model.ConfidenceMedium || len(doc.Hypotheses[0].EvidenceIDs) != 1 {
		t.Errorf("payment's line not sent: %+v, want MEDIUM citing only order's line", doc.Hypotheses)
	}
}

// The stored report shows the lines it cites, as the model saw them
// (redacted), so "evidence-backed" can be checked without Loki. Nothing
// stored may hold what redaction removed from the prompt.
func TestProcessorStoresRedactedEvidence(t *testing.T) {
	t.Parallel()
	logs := []fakeLog{
		{svc: "inventory-service", level: "ERROR", reqID: "r1", msg: "stock check failed for alice@example.com", sec: 10},
		{svc: "order-service", level: "ERROR", reqID: "r1", msg: "inventory reservation failed for alice@example.com", sec: 11},
	}
	p := NewProcessor(NewFetcher(&fakeQuerier{logs: logs}, FetchConfig{}),
		newCorrelator(), newBuilder(ContextConfig{}), NewMockProvider(demoGraph), discardLogger)
	rep, err := p.Process(context.Background(), &model.Incident{Services: services, WindowStart: t0, WindowEnd: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	for name, stored := range map[string]string{"report": string(rep.Report), "log_coverage": string(rep.LogCoverage), "summary": rep.Summary} {
		if strings.Contains(stored, "alice@example.com") {
			t.Errorf("%s holds the unredacted email: %s", name, stored)
		}
	}

	var doc model.ReportDocument
	if err := json.Unmarshal(rep.Report, &doc); err != nil {
		t.Fatal(err)
	}
	cited := map[string]bool{}
	for _, h := range doc.Hypotheses {
		for _, id := range h.EvidenceIDs {
			cited[id] = true
		}
	}
	for _, it := range doc.Timeline {
		cited[it.LogID] = true
	}
	if len(cited) == 0 || len(doc.Evidence) != len(cited) {
		t.Fatalf("evidence %+v, want one entry per cited ID %v", doc.Evidence, cited)
	}
	for _, e := range doc.Evidence {
		if !cited[e.ID] || e.Service == "" || e.Time.IsZero() || !strings.Contains(e.Line, "[REDACTED:email]") {
			t.Errorf("evidence line %+v: want a cited, redacted line with service and time", e)
		}
	}
}
