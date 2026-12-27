// Package metrics exposes IncidentIQ's Prometheus metrics.
//
// Components do not import this package. Each declares the small observer
// interface it needs (worker.Observer, investigation.Observer,
// handler.AlertObserver) and *Metrics satisfies them all implicitly, so
// only main knows that Prometheus exists.
//
// Label values are always from small fixed sets (routes, outcomes,
// stages). Never an incident ID, request ID or client ID: every distinct
// label value is a separate time series stored forever, so unbounded
// values would grow Prometheus without limit.
package metrics

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const namespace = "incidentiq"

// Metrics holds every collector, on its own registry: no global state, so
// tests can build as many independent instances as they like.
type Metrics struct {
	reg *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec

	investigations        *prometheus.CounterVec
	investigationDuration *prometheus.HistogramVec
	stageDuration         *prometheus.HistogramVec

	llmRequests *prometheus.CounterVec
	llmDuration *prometheus.HistogramVec
	llmTokens   *prometheus.CounterVec

	lokiRequests *prometheus.CounterVec
	lokiDuration *prometheus.HistogramVec

	alerts *prometheus.CounterVec

	baselines *prometheus.CounterVec
}

// Buckets in seconds. An investigation spans log fetches and up to two
// model calls with retries, so its buckets reach the 5-minute job timeout.
var (
	httpBuckets          = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5}
	investigationBuckets = []float64{.5, 1, 2, 5, 10, 20, 30, 60, 120, 300}
	stageBuckets         = []float64{.001, .01, .1, .5, 1, 2, 5, 10, 30, 60, 120}
	llmBuckets           = []float64{.25, .5, 1, 2, 5, 10, 20, 30, 60, 120}
	lokiBuckets          = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}
)

func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "http_requests_total",
			Help: "HTTP requests by route pattern, method and status code.",
		}, []string{"route", "method", "code"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "http_request_duration_seconds",
			Help: "HTTP request latency by route pattern and method.", Buckets: httpBuckets,
		}, []string{"route", "method"}),
		investigations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "investigations_total",
			Help: "Investigation attempts by outcome: completed, retry, failed, abandoned, lease_lost, settle_error.",
		}, []string{"outcome"}),
		investigationDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "investigation_duration_seconds",
			Help: "Duration of one investigation attempt by outcome.", Buckets: investigationBuckets,
		}, []string{"outcome"}),
		stageDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "stage_duration_seconds",
			Help: "Duration of each pipeline stage: fetch, correlate, context, llm (answer and repair).", Buckets: stageBuckets,
		}, []string{"stage"}),
		llmRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "llm_requests_total",
			Help: "Model API requests by provider and outcome (ok, timeout, rate_limited, quota_day, http_<code>, ...).",
		}, []string{"provider", "outcome"}),
		llmDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "llm_request_duration_seconds",
			Help: "Model API request latency by provider and outcome.", Buckets: llmBuckets,
		}, []string{"provider", "outcome"}),
		llmTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "llm_tokens_total",
			Help: "Tokens used by provider and direction (prompt, completion).",
		}, []string{"provider", "direction"}),
		lokiRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "loki_requests_total",
			Help: "Log store HTTP requests by outcome (ok, http_<code>, timeout, cancelled, transport).",
		}, []string{"outcome"}),
		lokiDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "loki_request_duration_seconds",
			Help: "Log store HTTP request latency by outcome.", Buckets: lokiBuckets,
		}, []string{"outcome"}),
		baselines: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "discovery_baselines_total",
			Help: "Discovery baselines by status: ok, truncated, partial, failed, off.",
		}, []string{"status"}),
		alerts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "alerts_total",
			Help: "Alert webhook deliveries by outcome: created, duplicate, skipped, rejected, invalid, error.",
		}, []string{"outcome"}),
	}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.httpRequests, m.httpDuration,
		m.investigations, m.investigationDuration, m.stageDuration,
		m.llmRequests, m.llmDuration, m.llmTokens,
		m.lokiRequests, m.lokiDuration,
		m.alerts, m.baselines,
	)
	return m
}

// Registry is for tests and for registering further collectors.
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// Handler serves /metrics. A failing collector (the queue query when the
// database is down) must not hide every other metric, hence
// ContinueOnError.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})
}

// --- observers (implemented for worker, investigation and handler) ------

func (m *Metrics) InvestigationSettled(outcome string, d time.Duration) {
	m.investigations.WithLabelValues(outcome).Inc()
	m.investigationDuration.WithLabelValues(outcome).Observe(d.Seconds())
}

func (m *Metrics) Stage(stage string, d time.Duration) {
	m.stageDuration.WithLabelValues(stage).Observe(d.Seconds())
}

func (m *Metrics) LLMCall(provider, outcome string, d time.Duration) {
	m.llmRequests.WithLabelValues(provider, outcome).Inc()
	m.llmDuration.WithLabelValues(provider, outcome).Observe(d.Seconds())
}

func (m *Metrics) LLMTokens(provider string, prompt, completion int) {
	m.llmTokens.WithLabelValues(provider, "prompt").Add(float64(prompt))
	m.llmTokens.WithLabelValues(provider, "completion").Add(float64(completion))
}

func (m *Metrics) Alert(outcome string) { m.alerts.WithLabelValues(outcome).Inc() }

func (m *Metrics) Baseline(status string) { m.baselines.WithLabelValues(status).Inc() }

// --- HTTP server -------------------------------------------------------

// HTTP records every request. route maps a request to the pattern that
// serves it (e.g. "GET /api/v1/incidents/{id}"), so that all incidents
// share one series. It must be computed by asking the mux: the pattern a
// mux records lives on its own copy of the request, which middleware
// outside it never sees.
func (m *Metrics) HTTP(route func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			rt, method := route(r), methodLabel(r.Method)
			m.httpRequests.WithLabelValues(rt, method, strconv.Itoa(rec.status)).Inc()
			m.httpDuration.WithLabelValues(rt, method).Observe(time.Since(start).Seconds())
		})
	}
}

// methodLabel bounds the method label: any token is a valid HTTP method,
// so a client could otherwise create series without limit.
func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions:
		return m
	}
	return "OTHER"
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// --- Loki client ----------------------------------------------------------

// LokiTransport wraps the log store client's transport: every HTTP attempt
// (retries and pages included) is counted.
func (m *Metrics) LokiTransport(next http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		start := time.Now()
		resp, err := next.RoundTrip(r)
		outcome := "ok"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			outcome = "timeout"
		case errors.Is(err, context.Canceled):
			outcome = "cancelled"
		case err != nil:
			outcome = "transport"
		case resp.StatusCode/100 != 2:
			outcome = "http_" + strconv.Itoa(resp.StatusCode)
		}
		m.lokiRequests.WithLabelValues(outcome).Inc()
		m.lokiDuration.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
		return resp, err
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
