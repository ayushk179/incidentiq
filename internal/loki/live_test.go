package loki

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Live tests run against a real Loki (the docker-compose stack), to check
// what a fake cannot: that real Loki accepts our LogQL and paginates the way
// the client assumes. Skipped unless LOKI_LIVE_URL is set:
//
//	make up && make scenario-b
//	LOKI_LIVE_URL=http://localhost:3100 go test -run Live -v ./internal/loki/

func liveClient(t *testing.T, pageSize int) *Client {
	t.Helper()
	u := os.Getenv("LOKI_LIVE_URL")
	if u == "" {
		t.Skip("LOKI_LIVE_URL not set")
	}
	return New(Config{BaseURL: u, PageSize: pageSize, MaxLines: 5000}, nil)
}

var services = []string{"order-service", "payment-service", "inventory-service"}

func liveWindow() (time.Time, time.Time) {
	end := time.Now()
	return end.Add(-24 * time.Hour), end
}

func TestLiveQueries(t *testing.T) {
	c := liveClient(t, 1000)
	start, end := liveWindow()
	ctx := context.Background()

	for _, svc := range services {
		all, err := c.QueryRange(ctx, Query{Service: svc, Start: start, End: end})
		if err != nil {
			t.Fatalf("%s all: %v", svc, err)
		}
		errs, err := c.QueryRange(ctx, Query{Service: svc, Level: LevelError, Start: start, End: end})
		if err != nil {
			t.Fatalf("%s errors: %v", svc, err)
		}
		t.Logf("%-18s lines=%d (pages=%d truncated=%v) errors=%d", svc, len(all.Entries), all.Pages, all.Truncated, len(errs.Entries))
		for _, e := range errs.Entries {
			if e.Labels[LabelLevel] != LevelError {
				t.Errorf("%s: error query returned level %q", svc, e.Labels[LabelLevel])
			}
		}
	}
}

// Real Loki must parse an escaped injection attempt as a plain string:
// a 400 here would mean our quoting does not match LogQL's.
func TestLiveEscapedQueryIsAccepted(t *testing.T) {
	c := liveClient(t, 1000)
	start, end := liveWindow()

	res, err := c.QueryRange(context.Background(), Query{
		Service: "order-service", RequestID: `x"} or {service=~".+`,
		Contains: []string{`back\slash`, "new\nline"}, Start: start, End: end,
	})
	if err != nil {
		t.Fatalf("Loki rejected escaped query %q: %v", res.Query, err)
	}
	if len(res.Entries) != 0 {
		t.Errorf("injection-shaped request ID matched %d lines, want 0", len(res.Entries))
	}
}

// Paging through real Loki with a tiny page must return exactly what one
// big page returns: same lines, same order, nothing lost or duplicated.
func TestLivePaginationMatchesSinglePage(t *testing.T) {
	big := liveClient(t, 5000)
	small := liveClient(t, 7)
	start, end := liveWindow()
	ctx := context.Background()

	for _, svc := range services {
		q := Query{Service: svc, Start: start, End: end}
		want, err := big.QueryRange(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if want.Truncated {
			t.Skipf("%s has more than 5000 lines in 24h; comparison needs one complete page", svc)
		}
		got, err := small.QueryRange(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(got.Entries, want.Entries, func(a, b Entry) bool {
			return a.Timestamp.Equal(b.Timestamp) && a.Line == b.Line && a.stream == b.stream
		}) {
			t.Errorf("%s: paged result (%d lines, %d pages) differs from single page (%d lines)",
				svc, len(got.Entries), got.Pages, len(want.Entries))
			continue
		}
		t.Logf("%-18s %d lines: 1 request vs %d requests with page size 7, identical", svc, len(want.Entries), got.Pages)
	}
}

// Take a real request ID from the logs and check that the request-ID query
// returns lines for it, and only for it.
func TestLiveRequestIDQuery(t *testing.T) {
	c := liveClient(t, 1000)
	start, end := liveWindow()
	ctx := context.Background()

	errs, err := c.QueryRange(ctx, Query{Service: "order-service", Level: LevelError, Start: start, End: end})
	if err != nil {
		t.Fatal(err)
	}
	var reqID string
	for _, e := range slices.Backward(errs.Entries) {
		var line struct {
			RequestID string `json:"request_id"`
		}
		if json.Unmarshal([]byte(e.Line), &line) == nil && line.RequestID != "" {
			reqID = line.RequestID
			break
		}
	}
	if reqID == "" {
		t.Skip("no order-service error line with a request_id; run a failure scenario first")
	}

	total := 0
	for _, svc := range services {
		res, err := c.QueryRange(ctx, Query{Service: svc, RequestID: reqID, Start: start, End: end})
		if err != nil {
			t.Fatalf("%s: %v", svc, err)
		}
		for _, e := range res.Entries {
			if !strings.Contains(e.Line, reqID) {
				t.Errorf("%s: line without the request ID: %s", svc, e.Line)
			}
		}
		total += len(res.Entries)
		t.Logf("request %s: %-18s %d lines", reqID, svc, len(res.Entries))
	}
	if total == 0 {
		t.Error("request ID taken from the logs matched no lines")
	}
}
