package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/investigation"
	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/model"
)

// TestLiveScenarioB sends scenario B's evidence through the whole pipeline
// (fetch from canned lines, correlate, context, Gemini, validate, repair)
// to the real API. It costs 1-2 requests of the daily quota, so it runs
// only when asked:
//
//	GEMINI_LIVE=1 GEMINI_API_KEY=... go test -v -run Live ./internal/llm/gemini/
func TestLiveScenarioB(t *testing.T) {
	if os.Getenv("GEMINI_LIVE") != "1" || os.Getenv("GEMINI_API_KEY") == "" {
		t.Skip("set GEMINI_LIVE=1 and GEMINI_API_KEY to call the real API")
	}
	modelName := os.Getenv("LLM_MODEL")
	client, err := New(Config{APIKey: os.Getenv("GEMINI_API_KEY"), Model: modelName, MaxRetries: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}

	graph := investigation.CallGraph{"order-service": {"payment-service", "inventory-service"}}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	proc := investigation.NewProcessor(
		investigation.NewFetcher(scenarioBLogs{}, investigation.FetchConfig{}),
		investigation.NewCorrelator(graph, investigation.DefaultSkewTolerance),
		investigation.NewContextBuilder(investigation.ContextConfig{}, graph),
		client, logger,
	)
	inc := &model.Incident{
		Title: "checkout failing", Description: "customers report failed orders",
		Services:    []string{"order-service", "payment-service", "inventory-service"},
		WindowStart: base, WindowEnd: base.Add(time.Minute),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rep, err := proc.Process(ctx, inc)
	if err != nil {
		t.Fatalf("pipeline failed: %v", err)
	}

	var doc model.ReportDocument
	_ = json.Unmarshal(rep.Report, &doc)
	pretty, _ := json.MarshalIndent(doc, "", "  ")
	t.Logf("model %s, tokens %d/%d\nreport:\n%s\nlog_coverage: %s",
		rep.LLMModel, *rep.PromptTokens, *rep.CompletionTokens, pretty, rep.LogCoverage)
	if len(doc.Hypotheses) == 0 || doc.Hypotheses[0].OriginatingService != "inventory-service" {
		t.Errorf("expected inventory-service as the top hypothesis (scenario B)")
	}
}

var base = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// scenarioBLogs answers queries with the real scenario B lines.
type scenarioBLogs struct{}

func (scenarioBLogs) QueryRange(_ context.Context, q loki.Query) (loki.Result, error) {
	lines := []struct {
		ms                      int
		svc, level, msg, extras string
	}{
		{0, "order-service", "INFO", "received order", `,"order_id":"ord-B001","amount":89.99,"item":"keyboard"`},
		{14, "payment-service", "INFO", "processing payment", `,"order_id":"ord-B001","amount":89.99`},
		{15, "payment-service", "INFO", "payment completed", `,"order_id":"ord-B001"`},
		{17, "inventory-service", "INFO", "reserving inventory", `,"order_id":"ord-B001","item":"keyboard"`},
		{18, "inventory-service", "ERROR", "inventory unavailable", `,"order_id":"ord-B001","reason":"simulated out-of-stock"`},
		{19, "order-service", "ERROR", "inventory reservation failed", `,"order_id":"ord-B001","error":"inventory-service returned 500"`},
	}
	const req = "req-scenario-ord-B001"
	var res loki.Result
	for _, l := range lines {
		if l.svc != q.Service || (q.Level != "" && l.level != q.Level) {
			continue
		}
		at := base.Add(time.Duration(l.ms) * time.Millisecond)
		res.Entries = append(res.Entries, loki.Entry{
			Timestamp: at,
			Labels:    map[string]string{"service": l.svc, "level": l.level},
			Line: fmt.Sprintf(`{"time":%q,"level":%q,"msg":%q,"request_id":%q%s}`,
				at.Format(time.RFC3339Nano), l.level, l.msg, req, l.extras),
		})
	}
	return res, nil
}
