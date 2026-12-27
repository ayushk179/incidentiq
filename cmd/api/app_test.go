package main

// End-to-end failure tests: the production wiring (newApp) against a real
// Postgres (testcontainers), a fake Loki behind HTTP (so the real Loki
// client runs) and a fake Gemini behind HTTP (so the real Gemini client
// runs, with its retries and permanent errors). Each test scripts a failure,
// posts an incident through the API, and checks where the incident ends up.
//
// The tests share one database and every app claims any pending incident,
// so they do not run in parallel (t.Setenv enforces that too).

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/ayushk179/incidentiq/internal/alert"
	"github.com/ayushk179/incidentiq/internal/config"
	"github.com/ayushk179/incidentiq/internal/db"
	"github.com/ayushk179/incidentiq/internal/eval"
	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/middleware"
)

var (
	testDSN       string
	testDB        *pgxpool.Pool
	testContainer string // Docker ID, to pause the database
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping end-to-end tests in -short mode")
		os.Exit(0)
	}
	os.Exit(runTests(m))
}

// runTests exists so deferred cleanup runs before os.Exit, which skips defers.
func runTests(m *testing.M) int {
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("incidentiq_e2e"),
		postgres.WithUsername("test"),
		postgres.WithPassword("test"),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start postgres container: %v\n", err)
		return 1
	}
	defer func() {
		if err := testcontainers.TerminateContainer(ctr); err != nil {
			fmt.Fprintf(os.Stderr, "terminate container: %v\n", err)
		}
	}()
	testContainer = ctr.GetContainerID()

	if testDSN, err = ctr.ConnectionString(ctx, "sslmode=disable"); err != nil {
		fmt.Fprintf(os.Stderr, "connection string: %v\n", err)
		return 1
	}
	if testDB, err = pgxpool.New(ctx, testDSN); err != nil {
		fmt.Fprintf(os.Stderr, "db pool: %v\n", err)
		return 1
	}
	defer testDB.Close()
	if err := db.RunMigrations(stdlib.OpenDBFromPool(testDB)); err != nil {
		fmt.Fprintf(os.Stderr, "migrations: %v\n", err)
		return 1
	}
	return m.Run()
}

// --- the system under test ---------------------------------------------

type testApp struct {
	url        string
	metricsURL string       // the separate metrics listener
	client     *http.Client // sends testAPIKey, like a real API client
	stop       func()       // shut down like run() does: stop intake, drain workers
}

// testAPIKey authenticates the e2e tests: the app runs with auth on, as in
// production.
const testAPIKey = "iq_e2e-test-key"

// bearer adds an API key to every request.
type bearer struct {
	key  string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context()) // a RoundTripper must not modify the caller's request
	r.Header.Set("Authorization", "Bearer "+b.key)
	return b.next.RoundTrip(r)
}

// startApp builds the app exactly as main does, from environment variables
// (so config validation runs too). env overrides the defaults below, which
// shrink every timer so a failure test takes seconds, not minutes.
func startApp(t *testing.T, lokiURL, geminiURL string, env map[string]string) *testApp {
	t.Helper()
	vars := map[string]string{
		"DATABASE_URL":          testDSN,
		"LOKI_URL":              lokiURL,
		"LOKI_TIMEOUT":          "1s",
		"LOKI_MAX_RETRIES":      "1",
		"LLM_PROVIDER":          "gemini",
		"GEMINI_API_KEY":        "test-key",
		"GEMINI_BASE_URL":       geminiURL,
		"LLM_RPM":               "0",
		"LLM_TIMEOUT":           "1s",
		"LLM_MAX_RETRIES":       "2",
		"WORKER_CONCURRENCY":    "1",
		"WORKER_POLL_INTERVAL":  "50ms",
		"WORKER_JOB_TIMEOUT":    "10s",
		"WORKER_SHUTDOWN_GRACE": "100ms",
		"REAPER_INTERVAL":       "100ms",
		"API_KEYS":              "e2e:" + middleware.HashAPIKey(testAPIKey),
	}
	for k, v := range env {
		vars[k] = v
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	logger := slog.New(slog.NewJSONHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelInfo}))
	a, err := newApp(cfg, testDB, logger)
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}

	srv := httptest.NewServer(a.handler)
	metricsSrv := httptest.NewServer(a.metrics)
	t.Cleanup(metricsSrv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	wait := a.runBackground(ctx)
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		srv.Close()
		cancel()
		wait()
	}
	t.Cleanup(stop)
	return &testApp{url: srv.URL, metricsURL: metricsSrv.URL, stop: stop,
		client: &http.Client{Transport: bearer{key: testAPIKey, next: http.DefaultTransport}}}
}

// --- fake Loki: the eval case's lines, behind Loki's HTTP API -----------

type fakeLoki struct {
	logs *eval.FakeLoki
	// fail, if set, makes a query answer 503. It sees the query's service
	// and level label (level is "" for a request trace).
	fail     func(service, level string) bool
	requests atomic.Int64
}

var (
	reService = regexp.MustCompile(`service="([^"]+)"`)
	reLevel   = regexp.MustCompile(`level="([^"]+)"`)
	reReqID   = regexp.MustCompile(`request_id="([^"]+)"`)
)

func newFakeLoki(t *testing.T, caseID string, fail func(service, level string) bool) *httptest.Server {
	t.Helper()
	cases, err := eval.LoadCases()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeLoki{fail: fail}
	for _, c := range cases {
		if c.ID == caseID {
			if f.logs, err = eval.NewFakeLoki(c); err != nil {
				t.Fatal(err)
			}
		}
	}
	if f.logs == nil {
		t.Fatalf("no eval case %q", caseID)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

// ServeHTTP parses just enough of the LogQL our client writes (see
// loki.Query.LogQL) to filter the same way Loki would.
func (f *fakeLoki) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	q := r.URL.Query()
	logql := q.Get("query")
	match := func(re *regexp.Regexp) string {
		if m := re.FindStringSubmatch(logql); m != nil {
			return m[1]
		}
		return ""
	}
	query := loki.Query{Service: match(reService), Level: match(reLevel), RequestID: match(reReqID)}
	if f.fail != nil && f.fail(query.Service, query.Level) {
		http.Error(w, "loki is down", http.StatusServiceUnavailable)
		return
	}
	startNS, _ := strconv.ParseInt(q.Get("start"), 10, 64)
	endNS, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	query.Start, query.End = time.Unix(0, startNS), time.Unix(0, endNS)

	res, _ := f.logs.QueryRange(r.Context(), query)
	type stream struct {
		Stream map[string]string `json:"stream"`
		Values [][2]string       `json:"values"`
	}
	streams := []stream{}
	for _, e := range res.Entries {
		streams = append(streams, stream{e.Labels, [][2]string{{strconv.FormatInt(e.Timestamp.UnixNano(), 10), e.Line}}})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "success",
		"data":   map[string]any{"resultType": "streams", "result": streams},
	})
}

// --- fake Gemini: a scripted handler per call ---------------------------

type fakeGemini struct {
	calls  atomic.Int64
	answer func(call int, w http.ResponseWriter, r *http.Request)
}

func newFakeGemini(t *testing.T, answer func(call int, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *fakeGemini) {
	t.Helper()
	f := &fakeGemini{answer: answer}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.answer(int(f.calls.Add(1)), w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, f
}

// validReportB is an answer the validator accepts for eval case B: L001
// is always among the lines sent, and MEDIUM needs no origin line.
const validReportB = `{"verdict":"ROOT_CAUSE_IDENTIFIED","summary":"inventory-service failed to reserve stock",` +
	`"hypotheses":[{"rank":1,"title":"Inventory reservation error","originatingService":"inventory-service",` +
	`"confidence":"MEDIUM","reasoning":"order-service reports the inventory failure","evidenceIds":["L001"]}],` +
	`"timeline":[],"affectedServices":["inventory-service"],"remediation":[],"uncertainties":[]}`

func writeAnswer(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}},
			"finishReason": "STOP",
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 100, "candidatesTokenCount": 50},
	})
}

func writeError(w http.ResponseWriter, code int, status, details string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"fake","status":%q,"details":[%s]}}`, code, status, details)
}

// --- API helpers --------------------------------------------------------

type incidentView struct {
	Status       string `json:"status"`
	AttemptCount int    `json:"attemptCount"`
	LastError    string `json:"lastError"`
}

// createIncident posts an incident whose window covers the eval case logs.
func createIncident(t *testing.T, a *testApp) string {
	t.Helper()
	body := fmt.Sprintf(`{"title":"e2e","description":"failure test","services":["order-service","payment-service","inventory-service"],"startTime":%q,"endTime":%q}`,
		eval.Base.Add(-time.Minute).Format(time.RFC3339), eval.Base.Add(5*time.Minute).Format(time.RFC3339))
	resp, err := a.client.Post(a.url+"/api/v1/incidents", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		IncidentID string `json:"incidentId"`
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("create: HTTP %d: %s", resp.StatusCode, b)
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.IncidentID == "" {
		t.Fatalf("create: %v %+v", err, out)
	}
	return out.IncidentID
}

func getIncident(t *testing.T, a *testApp, id string) incidentView {
	t.Helper()
	resp, err := a.client.Get(a.url + "/api/v1/incidents/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var v incidentView
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// waitSettled polls until the incident is COMPLETED or FAILED. Retry
// backoff is 10s and more in production; rather than add a setting only
// tests would use, it moves a waiting retry's next_run_at to now (the same
// "fast-forward in SQL" the repository tests use for leases).
func waitSettled(t *testing.T, a *testApp, id string, within time.Duration) incidentView {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		v := getIncident(t, a, id)
		if v.Status == "COMPLETED" || v.Status == "FAILED" {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("incident still %s after %s: %+v", v.Status, within, v)
		}
		if _, err := testDB.Exec(context.Background(),
			"UPDATE incidents SET next_run_at = now() WHERE id = $1 AND status = 'PENDING' AND next_run_at > now()", id); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func reset(t *testing.T) {
	t.Helper()
	if _, err := testDB.Exec(context.Background(), "TRUNCATE incidents CASCADE"); err != nil {
		t.Fatal(err)
	}
}

func reportCount(t *testing.T, id string) int {
	t.Helper()
	var n int
	if err := testDB.QueryRow(context.Background(),
		"SELECT count(*) FROM investigation_reports WHERE incident_id = $1", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// --- the scenarios ------------------------------------------------------

func TestFailures(t *testing.T) {
	tests := []struct {
		name        string
		lokiFail    func(service, level string) bool
		gemini      func(call int, w http.ResponseWriter, r *http.Request)
		env         map[string]string
		wantStatus  string
		wantAttempt int
		wantCalls   int64  // HTTP requests Gemini received
		wantError   string // substring of lastError
		check       func(t *testing.T, a *testApp, id string)
	}{
		{
			name:        "loki down for every query: retried, then FAILED",
			lokiFail:    func(string, string) bool { return true },
			gemini:      func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, validReportB) },
			wantStatus:  "FAILED",
			wantAttempt: 3,
			wantCalls:   0,
			wantError:   "no logs could be fetched",
		},
		{
			name:        "loki down for one service: completed, gap recorded",
			lokiFail:    func(service, level string) bool { return service == "payment-service" && level == "ERROR" },
			gemini:      func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, validReportB) },
			wantStatus:  "COMPLETED",
			wantAttempt: 1,
			wantCalls:   1,
			check: func(t *testing.T, a *testApp, id string) {
				resp, err := a.client.Get(a.url + "/api/v1/incidents/" + id + "/report")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				var rep struct {
					LogCoverage struct {
						ErrorFetches []struct {
							Service string `json:"service"`
							Error   string `json:"error"`
						} `json:"errorFetches"`
					} `json:"logCoverage"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
					t.Fatal(err)
				}
				var gap bool
				for _, f := range rep.LogCoverage.ErrorFetches {
					if f.Service == "payment-service" && f.Error != "" {
						gap = true
					}
				}
				if !gap {
					t.Errorf("report coverage does not record payment-service's failure: %+v", rep.LogCoverage)
				}
			},
		},
		{
			name: "gemini 503 twice, then answers: client retries inside one attempt",
			gemini: func(call int, w http.ResponseWriter, _ *http.Request) {
				if call <= 2 {
					writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "")
					return
				}
				writeAnswer(w, validReportB)
			},
			wantStatus:  "COMPLETED",
			wantAttempt: 1,
			wantCalls:   3,
			check: func(t *testing.T, a *testApp, id string) {
				// The report says why the analysis needed 3 requests.
				resp, err := a.client.Get(a.url + "/api/v1/incidents/" + id + "/report")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				var rep struct {
					LogCoverage struct {
						LLMCalls []struct {
							Outcome string `json:"outcome"`
						} `json:"llmCalls"`
					} `json:"logCoverage"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, c := range rep.LogCoverage.LLMCalls {
					got = append(got, c.Outcome)
				}
				if strings.Join(got, ",") != "http_503,http_503,ok" {
					t.Errorf("report llmCalls = %v, want http_503,http_503,ok", got)
				}
			},
		},
		{
			name: "gemini daily quota exhausted: FAILED at once, no retries",
			gemini: func(_ int, w http.ResponseWriter, _ *http.Request) {
				writeError(w, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED",
					`{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier"}]}`)
			},
			wantStatus:  "FAILED",
			wantAttempt: 1,
			wantCalls:   1,
			wantError:   "1 request: quota_day",
		},
		{
			// Decision (2026-12-25): invalid output stays retryable, because a
			// fresh attempt often succeeds. This pins the worst-case cost:
			// 3 attempts x (answer + one repair) = 6 calls.
			name:        "gemini answers invalid JSON every time: retried, 6 calls, FAILED",
			gemini:      func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, "this is not json") },
			wantStatus:  "FAILED",
			wantAttempt: 3,
			wantCalls:   6,
			wantError:   "failed validation",
		},
		{
			name: "gemini hangs past LLM_TIMEOUT: attempt fails on time, retry completes",
			gemini: func(call int, w http.ResponseWriter, r *http.Request) {
				if call == 1 {
					<-r.Context().Done() // never answers; the client gives up
					return
				}
				writeAnswer(w, validReportB)
			},
			env:         map[string]string{"LLM_MAX_RETRIES": "0"},
			wantStatus:  "COMPLETED",
			wantAttempt: 2,
			wantCalls:   2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reset(t)
			lokiSrv := newFakeLoki(t, "B", tt.lokiFail)
			geminiSrv, gem := newFakeGemini(t, tt.gemini)
			a := startApp(t, lokiSrv.URL, geminiSrv.URL, tt.env)

			id := createIncident(t, a)
			v := waitSettled(t, a, id, 30*time.Second)

			if v.Status != tt.wantStatus || v.AttemptCount != tt.wantAttempt {
				t.Errorf("incident = %s after %d attempts, want %s after %d (lastError %q)",
					v.Status, v.AttemptCount, tt.wantStatus, tt.wantAttempt, v.LastError)
			}
			if got := gem.calls.Load(); got != tt.wantCalls {
				t.Errorf("gemini received %d requests, want %d", got, tt.wantCalls)
			}
			if !strings.Contains(v.LastError, tt.wantError) {
				t.Errorf("lastError = %q, want it to contain %q", v.LastError, tt.wantError)
			}
			wantReports := 0
			if tt.wantStatus == "COMPLETED" {
				wantReports = 1
			}
			if n := reportCount(t, id); n != wantReports {
				t.Errorf("%d reports stored, want %d", n, wantReports)
			}
			if tt.check != nil {
				tt.check(t, a, id)
			}
		})
	}
}

// TestRestartMidJob: process A is shut down while it waits on the LLM. It
// hands the job back (not its fault, so the attempt is not counted), and
// process B picks it up at once, without waiting for A's lease to expire:
// one report, nothing lost or duplicated. (A crash cannot release; the
// reaper tests cover that path.)
func TestRestartMidJob(t *testing.T) {
	reset(t)
	lokiSrv := newFakeLoki(t, "B", nil)
	inFlight := make(chan struct{})
	geminiSrv, gem := newFakeGemini(t, func(call int, w http.ResponseWriter, r *http.Request) {
		if call == 1 {
			close(inFlight)
			<-r.Context().Done() // A is stopped while waiting here
			return
		}
		writeAnswer(w, validReportB)
	})
	// A long LLM timeout: A must be stopped by the shutdown, not time out.
	env := map[string]string{"LLM_TIMEOUT": "30s", "WORKER_JOB_TIMEOUT": "61s", "LLM_MAX_RETRIES": "0"}

	a := startApp(t, lokiSrv.URL, geminiSrv.URL, env)
	id := createIncident(t, a)
	select {
	case <-inFlight:
	case <-time.After(15 * time.Second):
		t.Fatal("A never called the LLM")
	}
	a.stop() // like SIGTERM: grace (100ms) runs out, the job is released

	var (
		status   string
		attempts int
		leased   bool
	)
	if err := testDB.QueryRow(context.Background(),
		"SELECT status, attempt_count, lease_token IS NOT NULL FROM incidents WHERE id = $1", id).
		Scan(&status, &attempts, &leased); err != nil {
		t.Fatal(err)
	}
	if status != "PENDING" || attempts != 0 || leased {
		t.Fatalf("after A stopped: %s, %d attempts, leased %v; want PENDING, 0, not leased (released)", status, attempts, leased)
	}

	b := startApp(t, lokiSrv.URL, geminiSrv.URL, env)
	v := waitSettled(t, b, id, 30*time.Second)
	if v.Status != "COMPLETED" || v.AttemptCount != 1 {
		t.Errorf("incident = %s after %d attempts, want COMPLETED after 1 (shutdown is not counted)", v.Status, v.AttemptCount)
	}
	if n := reportCount(t, id); n != 1 {
		t.Errorf("%d reports stored, want exactly 1", n)
	}
	if got := gem.calls.Load(); got != 2 {
		t.Errorf("gemini received %d requests, want 2 (A's abandoned one, B's)", got)
	}
}

// TestDatabaseUnreachable: with Postgres paused, /ready must say 503
// promptly (an orchestrator stops routing traffic) while /health stays 200
// (the process is alive; restarting it would not help).
func TestDatabaseUnreachable(t *testing.T) {
	reset(t)
	lokiSrv := newFakeLoki(t, "B", nil)
	geminiSrv, _ := newFakeGemini(t, func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, validReportB) })
	a := startApp(t, lokiSrv.URL, geminiSrv.URL, nil)

	docker := func(cmd string) {
		t.Helper()
		if out, err := exec.Command("docker", cmd, testContainer).CombinedOutput(); err != nil {
			t.Fatalf("docker %s: %v: %s", cmd, err, out)
		}
	}
	docker("pause")
	t.Cleanup(func() { docker("unpause") })

	client := &http.Client{Timeout: 5 * time.Second}
	get := func(path string) (int, time.Duration) {
		t.Helper()
		start := time.Now()
		resp, err := client.Get(a.url + path)
		if err != nil {
			t.Fatalf("GET %s: %v (after %s)", path, err, time.Since(start).Round(time.Millisecond))
		}
		_ = resp.Body.Close()
		return resp.StatusCode, time.Since(start)
	}
	if code, _ := get("/health"); code != http.StatusOK {
		t.Errorf("/health = %d, want 200", code)
	}
	code, took := get("/ready")
	if code != http.StatusServiceUnavailable {
		t.Errorf("/ready = %d, want 503", code)
	}
	if took > 3*time.Second {
		t.Errorf("/ready took %s; a probe needs a prompt answer", took)
	}
}

// --- Grafana alert webhook ---------------------------------------------

const webhookSecret = "e2e-webhook-secret-0123456789"

// notification builds a Grafana webhook body for one alert on service.
func notification(status, service string, startsAt time.Time, summary string) []byte {
	b, _ := json.Marshal(map[string]any{
		"receiver": "incidentiq", "status": status, "groupKey": `{}/{}:{alertname="HighErrorRate"}`,
		"groupLabels": map[string]string{"alertname": "HighErrorRate"}, "truncatedAlerts": 0,
		"alerts": []map[string]any{{
			"status": status, "startsAt": startsAt.Format(time.RFC3339Nano), "fingerprint": "abc",
			"labels":      map[string]string{"alertname": "HighErrorRate", "service": service},
			"annotations": map[string]string{"summary": summary},
		}},
	})
	return b
}

// postAlert signs body (unless sig is given) and posts it like Grafana does.
func postAlert(t *testing.T, a *testApp, body []byte, sig string) (int, map[string]any) {
	t.Helper()
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	if sig == "" {
		sig = alert.Sign([]byte(webhookSecret), ts, body)
	}
	req, _ := http.NewRequest(http.MethodPost, a.url+"/api/v1/alerts/grafana", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Grafana-Alerting-Timestamp", ts)
	req.Header.Set("X-Grafana-Alerting-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func incidentCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := testDB.QueryRow(context.Background(), "SELECT count(*) FROM incidents").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAlertWebhookDisabledWithoutSecret(t *testing.T) {
	reset(t)
	lokiSrv := newFakeLoki(t, "B", nil)
	geminiSrv, _ := newFakeGemini(t, func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, validReportB) })
	a := startApp(t, lokiSrv.URL, geminiSrv.URL, nil)

	code, _ := postAlert(t, a, notification("firing", "order-service", time.Now(), "x"), "")
	// Without the webhook route, the path falls under /api/, which needs
	// an API key: an unsigned (or signed) alert gets 401, never accepted.
	if code != http.StatusUnauthorized {
		t.Errorf("webhook without a configured secret: HTTP %d, want 401", code)
	}
	if n := incidentCount(t); n != 0 {
		t.Errorf("%d incidents created", n)
	}
}

func TestAlertWebhook(t *testing.T) {
	reset(t)
	lokiSrv := newFakeLoki(t, "B", nil)
	// The window ends now, so the eval case's logs (dated earlier) are
	// outside it: no errors, and the valid answer is NO_FAILURE_DETECTED.
	noFailure := `{"verdict":"NO_FAILURE_DETECTED","summary":"No errors were found in the window.","hypotheses":[],` +
		`"timeline":[],"affectedServices":[],"remediation":[],"uncertainties":[]}`
	geminiSrv, _ := newFakeGemini(t, func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, noFailure) })
	a := startApp(t, lokiSrv.URL, geminiSrv.URL, map[string]string{"GRAFANA_WEBHOOK_SECRET": webhookSecret})

	started := time.Now().Add(-2 * time.Minute)
	body := notification("firing", "order-service", started, "Error rate above threshold")

	// Unsigned or wrongly signed: rejected before the body is even parsed.
	if code, _ := postAlert(t, a, body, "deadbeef"); code != http.StatusUnauthorized {
		t.Errorf("bad signature: HTTP %d, want 401", code)
	}
	if n := incidentCount(t); n != 0 {
		t.Fatalf("a rejected request created %d incidents", n)
	}

	// Signed and firing: one investigation, over the alerting service and
	// everything it calls.
	code, out := postAlert(t, a, body, "")
	if code != http.StatusAccepted || out["outcome"] != "created" {
		t.Fatalf("first delivery: HTTP %d %v, want 202 created", code, out)
	}
	id, _ := out["incidentId"].(string)
	v := waitSettled(t, a, id, 30*time.Second)
	if v.Status != "COMPLETED" {
		t.Errorf("alert investigation = %s (%s), want COMPLETED", v.Status, v.LastError)
	}
	var services []string
	var source string
	if err := testDB.QueryRow(context.Background(), "SELECT services, source FROM incidents WHERE id = $1", id).Scan(&services, &source); err != nil {
		t.Fatal(err)
	}
	if source != "grafana_alert" || strings.Join(services, ",") != "order-service,inventory-service,payment-service" {
		t.Errorf("incident source %q services %v, want grafana_alert with order-service and its callees", source, services)
	}

	// Grafana re-sends the firing group (fresh timestamp, fresh signature).
	code, out = postAlert(t, a, body, "")
	if code != http.StatusOK || out["outcome"] != "duplicate" || out["incidentId"] != id {
		t.Errorf("repeat delivery: HTTP %d %v, want 200 duplicate of %s", code, out, id)
	}

	// Resolved: nothing to investigate.
	code, out = postAlert(t, a, notification("resolved", "order-service", started, "x"), "")
	if code != http.StatusOK || out["outcome"] != "skipped" || out["reason"] != "resolved" {
		t.Errorf("resolved: HTTP %d %v, want 200 skipped/resolved", code, out)
	}

	// Larger than the API's 64 KiB default is fine here (many alerts). It
	// starts after the group was last seen firing: a new episode.
	big := notification("firing", "payment-service", time.Now().Add(time.Minute), strings.Repeat("x", 100<<10))
	if code, out := postAlert(t, a, big, ""); code != http.StatusAccepted {
		t.Errorf("100 KiB notification: HTTP %d %v, want 202", code, out)
	}
	// ...but there is still a limit.
	huge := notification("firing", "payment-service", started, strings.Repeat("x", 2<<20))
	if code, _ := postAlert(t, a, huge, ""); code != http.StatusRequestEntityTooLarge {
		t.Errorf("2 MiB notification: HTTP %d, want 413", code)
	}
	if n := incidentCount(t); n != 2 {
		t.Errorf("%d incidents, want 2 (one per alert episode)", n)
	}

	createIncident(t, a) // an API incident the filter must leave out
	resp, err := a.client.Get(a.url + "/api/v1/incidents?source=grafana_alert")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var list struct {
		Items []struct {
			Source        string `json:"source"`
			AlertGroupKey string `json:"alertGroupKey"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || len(list.Items) != 2 || list.Items[0].Source != "grafana_alert" || list.Items[0].AlertGroupKey == "" {
		t.Errorf("list ?source=grafana_alert = %+v (err %v)", list, err)
	}
}

func TestAPIAuthentication(t *testing.T) {
	reset(t)
	lokiSrv := newFakeLoki(t, "B", nil)
	geminiSrv, _ := newFakeGemini(t, func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, validReportB) })
	a := startApp(t, lokiSrv.URL, geminiSrv.URL, nil)

	call := func(method, path, auth string) int {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{}`)
		}
		req, _ := http.NewRequest(method, a.url+path, body)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("%s %s: 401 without WWW-Authenticate", method, path)
		}
		return resp.StatusCode
	}
	tests := []struct {
		name, method, path, auth string
		want                     int
	}{
		{"health is open", "GET", "/health", "", 200},
		{"ready is open", "GET", "/ready", "", 200},
		{"list without a key", "GET", "/api/v1/incidents", "", 401},
		{"create without a key", "POST", "/api/v1/incidents", "", 401},
		{"wrong key", "GET", "/api/v1/incidents", "Bearer iq_wrong", 401},
		{"right key, wrong scheme", "GET", "/api/v1/incidents", "Basic " + testAPIKey, 401},
		{"right key", "GET", "/api/v1/incidents", "Bearer " + testAPIKey, 200},
		{"scheme is case-insensitive", "GET", "/api/v1/incidents", "bearer " + testAPIKey, 200},
		{"unknown API path still needs a key", "GET", "/api/v2/anything", "", 401},
		{"unknown API path with a key", "GET", "/api/v2/anything", "Bearer " + testAPIKey, 404},
	}
	for _, tt := range tests {
		if got := call(tt.method, tt.path, tt.auth); got != tt.want {
			t.Errorf("%s: %s %s = %d, want %d", tt.name, tt.method, tt.path, got, tt.want)
		}
	}

	// The creating client is recorded on the incident.
	id := createIncident(t, a)
	var createdBy *string
	if err := testDB.QueryRow(context.Background(), "SELECT created_by FROM incidents WHERE id = $1", id).Scan(&createdBy); err != nil {
		t.Fatal(err)
	}
	if createdBy == nil || *createdBy != "e2e" {
		t.Errorf("created_by = %v, want e2e", createdBy)
	}
}

// scrape returns the metrics text of a.
func scrape(t *testing.T, a *testApp) string {
	t.Helper()
	resp, err := http.Get(a.metricsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// metricValue finds the sample whose line starts with series (name and
// labels exactly as exposed) and returns its value, or -1.
func metricValue(text, series string) float64 {
	for line := range strings.SplitSeq(text, "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err == nil {
				return f
			}
		}
	}
	return -1
}

func TestMetrics(t *testing.T) {
	reset(t)
	lokiSrv := newFakeLoki(t, "B", nil)
	geminiSrv, _ := newFakeGemini(t, func(_ int, w http.ResponseWriter, _ *http.Request) { writeAnswer(w, validReportB) })
	a := startApp(t, lokiSrv.URL, geminiSrv.URL, map[string]string{"GRAFANA_WEBHOOK_SECRET": webhookSecret})

	id := createIncident(t, a)
	if v := waitSettled(t, a, id, 30*time.Second); v.Status != "COMPLETED" {
		t.Fatalf("status %s (%s)", v.Status, v.LastError)
	}
	if code, _ := postAlert(t, a, notification("firing", "order-service", time.Now(), "x"), "deadbeef"); code != http.StatusUnauthorized {
		t.Fatalf("bad signature: %d", code)
	}
	text := scrape(t, a)

	for _, c := range []struct {
		series string
		min    float64 // at least
	}{
		{`incidentiq_investigations_total{outcome="completed"}`, 1},
		{`incidentiq_investigation_duration_seconds_count{outcome="completed"}`, 1},
		{`incidentiq_stage_duration_seconds_count{stage="fetch"}`, 1},
		{`incidentiq_stage_duration_seconds_count{stage="llm"}`, 1},
		{`incidentiq_llm_requests_total{outcome="ok",provider="gemini"}`, 1},
		{`incidentiq_llm_tokens_total{direction="prompt",provider="gemini"}`, 1},
		{`incidentiq_loki_requests_total{outcome="ok"}`, 1},
		{`incidentiq_http_requests_total{code="202",method="POST",route="POST /api/v1/incidents"}`, 1},
		{`incidentiq_http_requests_total{code="200",method="GET",route="GET /api/v1/incidents/{id}"}`, 1},
		{`incidentiq_alerts_total{outcome="rejected"}`, 1},
		{`incidentiq_discovery_baselines_total{status="ok"}`, 1}, // BASELINE_WINDOW defaults to 1h
		{`incidentiq_queue_up`, 1},
		{`incidentiq_queue_jobs{status="PENDING"}`, 0},
		{`go_goroutines`, 1},
	} {
		if v := metricValue(text, c.series); v < c.min {
			t.Errorf("%s = %v, want >= %v", c.series, v, c.min)
		}
	}
	// Polling hit many IDs' URLs, but the route label is the pattern only.
	if strings.Contains(text, id) {
		t.Error("an incident ID appears in the metrics (unbounded label values)")
	}

	// Metrics are not on the public listener, so they need no API key and
	// expose nothing to API clients.
	resp, err := a.client.Get(a.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/metrics on the API listener: %d, want 404", resp.StatusCode)
	}
}
