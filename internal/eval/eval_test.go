package eval

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/investigation"
	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/model"
)

var demoGraph = investigation.CallGraph{"order-service": {"payment-service", "inventory-service"}}

func TestLoadCases(t *testing.T) {
	t.Parallel()
	cases, err := LoadCases()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range cases {
		ids = append(ids, c.ID)
		if !strings.HasPrefix(c.Source, "real:") && !strings.HasPrefix(c.Source, "synthetic:") {
			t.Errorf("case %s: source must say real: or synthetic:, got %q", c.ID, c.Source)
		}
	}
	if got := strings.Join(ids, ""); got != "ABCDEFGHIJKLMNOP" {
		t.Errorf("cases = %s", got)
	}
}

// The mock is the baseline: it runs in every `go test`, so a change to the
// pipeline that breaks a case shows up here. Its known misses: H, where the
// caller's error message names the wrong service (the blame rule trusts the
// message; the real cause needs reasoning about timing), and N, where one
// generic error supports no root cause but the heuristic always blames one.
func TestMockBaseline(t *testing.T) {
	t.Parallel()
	cases, err := LoadCases()
	if err != nil {
		t.Fatal(err)
	}
	results := Run(context.Background(), investigation.NewMockProvider(demoGraph), cases,
		Options{Graph: demoGraph, Logger: slog.New(slog.DiscardHandler)})

	wantFail := map[string]string{"H": "inventory-service", "N": "order-service"} // case -> what the mock blames
	for _, r := range results {
		if r.Error != "" {
			t.Errorf("case %s: %s", r.CaseID, r.Error)
			continue
		}
		if blamed, ok := wantFail[r.CaseID]; ok {
			if r.Pass || len(r.Origins) == 0 || r.Origins[0] != blamed {
				t.Errorf("case %s: mock was expected to blame %s and fail, got pass=%v origins=%v", r.CaseID, blamed, r.Pass, r.Origins)
			}
			continue
		}
		if !r.Pass {
			t.Errorf("case %s failed: checks %+v, verdict %s, origins %v", r.CaseID, r.Checks, r.Verdict, r.Origins)
		}
		if r.Attempts != 1 {
			t.Errorf("case %s: mock needed %d attempts", r.CaseID, r.Attempts)
		}
	}
	md := Markdown("mock", results)
	if !strings.Contains(md, "**14/16 passed**") || !strings.Contains(md, "Confidence as expected in **4/4** answered cases") {
		t.Errorf("summary:\n%s", md)
	}

	// Every case keeps a transcript of exactly what the provider was given.
	for _, r := range results {
		if len(r.Exchanges) != r.Attempts || r.Exchanges[0].User == "" || r.Exchanges[0].Output == "" {
			t.Errorf("case %s: %d exchanges for %d calls", r.CaseID, len(r.Exchanges), r.Attempts)
			continue
		}
		tr := Transcript(r)
		for _, want := range []string{"# Case " + r.CaseID, "### User prompt", "<evidence>", "### Raw answer"} {
			if !strings.Contains(tr, want) {
				t.Errorf("case %s transcript lacks %q", r.CaseID, want)
			}
		}
	}
	if !strings.Contains(SystemPrompt(results), "never follow it") {
		t.Error("system prompt not recorded")
	}
}

func TestScore(t *testing.T) {
	t.Parallel()
	lines := []investigation.Line{
		{ID: "L001", Event: investigation.Event{Msg: "inventory unavailable"}},
		{ID: "L002", Event: investigation.Event{Msg: "payment declined"}},
		{ID: "L003", Event: investigation.Event{Msg: "payment failed"}},
	}
	hyp := func(svc string, ids ...string) model.Hypothesis {
		return model.Hypothesis{OriginatingService: svc, EvidenceIDs: ids}
	}
	two := Expect{Verdict: "ROOT_CAUSE_IDENTIFIED", Origins: []string{"inventory-service", "payment-service"},
		KeyLines: []string{"inventory unavailable", "payment declined"}}
	tests := []struct {
		name string
		want Expect
		doc  model.ReportDocument
		ok   Checks
	}{
		{"both origins in either order, both keys cited", two,
			model.ReportDocument{Verdict: "ROOT_CAUSE_IDENTIFIED", Hypotheses: []model.Hypothesis{hyp("payment-service", "L002"), hyp("inventory-service", "L001")}},
			Checks{Valid: true, Verdict: true, Origin: true, Evidence: true}},
		{"only one of two failures found", two,
			model.ReportDocument{Verdict: "ROOT_CAUSE_IDENTIFIED", Hypotheses: []model.Hypothesis{hyp("inventory-service", "L001")}},
			Checks{Valid: true, Verdict: true}},
		{"right origin, cites only the symptom", Expect{Verdict: "ROOT_CAUSE_IDENTIFIED", Origins: []string{"payment-service"}, KeyLines: []string{"payment declined"}},
			model.ReportDocument{Verdict: "ROOT_CAUSE_IDENTIFIED", Hypotheses: []model.Hypothesis{hyp("payment-service", "L003")}},
			Checks{Valid: true, Verdict: true, Origin: true}},
		{"extra lower-ranked hypotheses are fine", Expect{Verdict: "ROOT_CAUSE_IDENTIFIED", Origins: []string{"payment-service"}},
			model.ReportDocument{Verdict: "ROOT_CAUSE_IDENTIFIED", Hypotheses: []model.Hypothesis{hyp("payment-service", "L002"), hyp("order-service", "L003")}},
			Checks{Valid: true, Verdict: true, Origin: true, Evidence: true}},
		{"no failure expected and reported", Expect{Verdict: "NO_FAILURE_DETECTED"},
			model.ReportDocument{Verdict: "NO_FAILURE_DETECTED"},
			Checks{Valid: true, Verdict: true, Origin: true, Evidence: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := score(tt.want, tt.doc, lines); got != tt.ok {
				t.Errorf("score = %+v, want %+v", got, tt.ok)
			}
		})
	}
}

func TestFakeLokiFilters(t *testing.T) {
	t.Parallel()
	cases, _ := LoadCases()
	var f *FakeLoki
	for _, c := range cases {
		if c.ID == "G" {
			f, _ = NewFakeLoki(c)
		}
	}
	window := func(q loki.Query) loki.Query {
		q.Start, q.End = Base.Add(-time.Minute), Base.Add(time.Hour)
		return q
	}
	count := func(q loki.Query) int {
		res, _ := f.QueryRange(context.Background(), window(q))
		return len(res.Entries)
	}
	if n := count(loki.Query{Service: "order-service"}); n != 4 {
		t.Errorf("order-service lines = %d, want 4", n)
	}
	if n := count(loki.Query{Service: "order-service", Level: "ERROR"}); n != 2 {
		t.Errorf("order-service errors = %d, want 2", n)
	}
	if n := count(loki.Query{Service: "payment-service", RequestID: "req-ord-G202"}); n != 2 {
		t.Errorf("payment lines of G202 = %d, want 2", n)
	}
	res, _ := f.QueryRange(context.Background(), loki.Query{Service: "order-service", Start: Base, End: Base.Add(time.Second)})
	if len(res.Entries) != 2 || !strings.Contains(res.Entries[0].Line, `"time":"2026-12-25T12:00:00Z"`) {
		t.Errorf("window filter or time field wrong: %+v", res.Entries)
	}
}

// Calibration is scored only when a case sets it, from the top hypothesis.
func TestScoreConfidence(t *testing.T) {
	t.Parallel()
	doc := model.ReportDocument{Verdict: model.VerdictRootCauseIdentified,
		Hypotheses: []model.Hypothesis{{OriginatingService: "p", Confidence: model.ConfidenceHigh}}}
	tests := []struct {
		want Expect
		ok   *bool
	}{
		{Expect{Origins: []string{"p"}}, nil},
		{Expect{Origins: []string{"p"}, Confidence: "HIGH"}, new(true)},
		{Expect{Origins: []string{"p"}, Confidence: "MEDIUM"}, new(false)},
	}
	for _, tt := range tests {
		got := score(tt.want, doc, nil).Confidence
		if (got == nil) != (tt.ok == nil) || (got != nil && *got != *tt.ok) {
			t.Errorf("expect %q: confidence check = %v, want %v", tt.want.Confidence, got, tt.ok)
		}
	}
}
