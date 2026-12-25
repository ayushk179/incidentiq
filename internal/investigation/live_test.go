package investigation

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
)

// TestLiveFetch runs the whole fetch (both phases, discovery included)
// against the real docker-compose Loki. Skipped unless LOKI_LIVE_URL is set:
//
//	make up && make scenario-a && make scenario-b
//	LOKI_LIVE_URL=http://localhost:3100 go test -run Live -v ./internal/investigation/
func TestLiveFetch(t *testing.T) {
	u := os.Getenv("LOKI_LIVE_URL")
	if u == "" {
		t.Skip("LOKI_LIVE_URL not set")
	}
	client := loki.New(loki.Config{BaseURL: u}, nil)
	end := time.Now()
	in := FetchInput{Services: services, Start: end.Add(-15 * time.Minute), End: end}

	ev, err := NewFetcher(client, FetchConfig{}).Fetch(context.Background(), in)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(ev.RequestIDs) == 0 {
		t.Skip("no error lines in the last 15 minutes; run a failure scenario first")
	}

	for _, c := range ev.Coverage.Discovery.Candidates {
		t.Logf("candidate %-28s services=%v errors=%d first=%s %q",
			c.RequestID, c.Services, c.ErrorCount, c.FirstErrorService, c.FirstErrorMsg)
	}
	for _, tr := range ev.Traces {
		t.Logf("trace %-28s %-18s %d lines", tr.RequestID, tr.Service, len(tr.Entries))
	}
	for _, c := range append(ev.Coverage.ErrorFetches, ev.Coverage.TraceFetches...) {
		if c.Error != "" {
			t.Errorf("fetch %s/%s failed: %s", c.Service, c.RequestID, c.Error)
		}
	}
	cov, _ := json.MarshalIndent(ev.Coverage.TraceFetches[:min(2, len(ev.Coverage.TraceFetches))], "", "  ")
	t.Logf("coverage sample:\n%s", cov)

	c := NewCorrelator(CallGraph{"order-service": {"payment-service", "inventory-service"}}, DefaultSkewTolerance).Correlate(ev)
	t.Logf("correlation stats: %+v", c.Stats)
	for _, rt := range c.Requests {
		t.Logf("request %s:", rt.RequestID)
		for _, e := range rt.Events {
			t.Logf("  %s %-18s %-5s %s", e.Time.Format("15:04:05.000000"), e.Service, e.Level, e.Msg)
		}
		var chain []string
		for _, fe := range rt.ErrorChain {
			chain = append(chain, fe.Service)
		}
		t.Logf("  error chain: %v", chain)
	}
}
