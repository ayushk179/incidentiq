package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestHTTPRouteLabelIsThePattern(t *testing.T) {
	t.Parallel()
	m := New()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/incidents/{id}", func(w http.ResponseWriter, _ *http.Request) {})
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	route := func(r *http.Request) string {
		if _, p := mux.Handler(r); p != "" {
			return p
		}
		return "unmatched"
	}
	h := m.HTTP(route)(mux)
	for _, path := range []string{"/api/v1/incidents/1", "/api/v1/incidents/2", "/api/v1/incidents/3", "/boom", "/nope"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	// Three incident IDs, one series: IDs never become label values.
	if n := testutil.CollectAndCount(m.httpRequests); n != 3 {
		t.Errorf("series = %d, want 3 (incident route, /boom, unmatched)", n)
	}
	for _, c := range []struct {
		route, code string
		want        float64
	}{
		{"GET /api/v1/incidents/{id}", "200", 3},
		{"GET /boom", "500", 1},
		{"unmatched", "404", 1},
	} {
		if got := testutil.ToFloat64(m.httpRequests.WithLabelValues(c.route, "GET", c.code)); got != c.want {
			t.Errorf("%s %s = %v, want %v", c.route, c.code, got, c.want)
		}
	}
}

func TestLokiTransportOutcomes(t *testing.T) {
	t.Parallel()
	m := New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: m.LokiTransport(http.DefaultTransport)}

	for _, path := range []string{"/ok", "/fail"} {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if _, err := client.Do(req); err == nil {
		t.Fatal("cancelled request succeeded")
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	_, _ = client.Do(req)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	_, _ = client.Get(closed.URL)

	for outcome, want := range map[string]float64{"ok": 1, "http_503": 1, "cancelled": 1, "timeout": 1, "transport": 1} {
		if got := testutil.ToFloat64(m.lokiRequests.WithLabelValues(outcome)); got != want {
			t.Errorf("loki %s = %v, want %v", outcome, got, want)
		}
	}
}

func TestQueueCollector(t *testing.T) {
	t.Parallel()
	up := New()
	up.RegisterQueue(func(context.Context) (QueueStats, error) {
		return QueueStats{Pending: 4, InProgress: 2, OldestDue: 90 * time.Second}, nil
	})
	want := `
# HELP incidentiq_queue_jobs Active jobs in the queue by status (PENDING, IN_PROGRESS). Finished jobs are counted by incidentiq_investigations_total.
# TYPE incidentiq_queue_jobs gauge
incidentiq_queue_jobs{status="IN_PROGRESS"} 2
incidentiq_queue_jobs{status="PENDING"} 4
# HELP incidentiq_queue_oldest_due_seconds Age of the oldest PENDING job that is due to run: grows when workers are stuck or saturated.
# TYPE incidentiq_queue_oldest_due_seconds gauge
incidentiq_queue_oldest_due_seconds 90
# HELP incidentiq_queue_up 1 if the queue state could be read at this scrape, 0 if the database did not answer.
# TYPE incidentiq_queue_up gauge
incidentiq_queue_up 1
`
	if err := testutil.GatherAndCompare(up.Registry(), strings.NewReader(want),
		"incidentiq_queue_jobs", "incidentiq_queue_oldest_due_seconds", "incidentiq_queue_up"); err != nil {
		t.Error(err)
	}

	down := New()
	down.RegisterQueue(func(context.Context) (QueueStats, error) { return QueueStats{}, errors.New("db down") })
	// Database down: queue_up 0 and no made-up zeros for the gauges.
	if n, err := testutil.GatherAndCount(down.Registry(), "incidentiq_queue_jobs"); err != nil || n != 0 {
		t.Errorf("queue_jobs series = %d (err %v), want none when the database is down", n, err)
	}
	if err := testutil.GatherAndCompare(down.Registry(), strings.NewReader(`
# HELP incidentiq_queue_up 1 if the queue state could be read at this scrape, 0 if the database did not answer.
# TYPE incidentiq_queue_up gauge
incidentiq_queue_up 0
`), "incidentiq_queue_up"); err != nil {
		t.Error(err)
	}
	// And the rest of /metrics still works.
	rec := httptest.NewRecorder()
	down.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "go_goroutines") {
		t.Errorf("/metrics with the database down: %d", rec.Code)
	}
}

// The method is client input: any token is a valid HTTP method, so an
// unbounded set of label values would grow the series without limit.
func TestHTTPMethodLabelIsBounded(t *testing.T) {
	t.Parallel()
	m := New()
	h := m.HTTP(func(*http.Request) string { return "unmatched" })(http.NotFoundHandler())
	for _, method := range []string{"GET", "POST", "FOO1", "FOO2", "FOO3"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/", nil))
	}
	if n := testutil.CollectAndCount(m.httpRequests); n != 3 {
		t.Errorf("series = %d, want 3 (GET, POST, OTHER)", n)
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("unmatched", "OTHER", "404")); got != 3 {
		t.Errorf("OTHER = %v, want 3", got)
	}
}
