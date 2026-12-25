package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration loaded from environment variables.
type Config struct {
	Addr            string
	LogLevel        slog.Level
	DatabaseURL     string
	AllowedServices []string
	MaxWindow       time.Duration

	// Worker pool (investigation engine).
	WorkerConcurrency   int
	WorkerPollInterval  time.Duration
	WorkerJobTimeout    time.Duration // lease = job timeout + worker.LeaseMargin
	WorkerMaxAttempts   int
	WorkerShutdownGrace time.Duration
	ReaperInterval      time.Duration

	// Loki and log retrieval.
	LokiURL          string
	LokiTimeout      time.Duration // per HTTP attempt
	LokiMaxRetries   int
	LokiPageSize     int
	LokiMaxLines     int           // per query
	FetchConcurrency int           // Loki requests in flight per investigation
	DiscoveryTopN    int           // request IDs followed when none is supplied
	BaselineWindow   time.Duration // error lines read before the window to tell new errors from usual ones; 0 = off

	// ServiceDependencies is the call graph: caller -> services it calls.
	// Used by correlation, the mock provider, and later alert ingestion.
	ServiceDependencies map[string][]string

	// LLM provider: "mock" (default, no key needed) or "gemini".
	LLMProvider        string
	LLMModel           string
	LLMTimeout         time.Duration // per HTTP request
	LLMMaxRetries      int
	LLMRPM             int // requests per minute for this process; 0 = no limit
	LLMMaxOutputTokens int
	GeminiAPIKey       string // secret: never logged
	GeminiBaseURL      string

	// What one investigation may send to the provider (see ContextBuilder).
	LLMMaxEvidenceChars int
	LLMMaxLineChars     int

	// Grafana Alerting webhook. The endpoint exists only when the secret
	// is set: a missing secret must never mean "accept unsigned alerts".
	GrafanaWebhookSecret          string // secret: never logged
	GrafanaWebhookMaxSkew         time.Duration
	GrafanaWebhookSignatureHeader string
	GrafanaWebhookTimestampHeader string
	AlertLookback                 time.Duration // window starts this long before the alert
	AlertServiceLabel             string        // alert label naming the service

	// API authentication: SHA-256 hex of each key -> client ID. Required
	// unless APIAuthDisabled is set explicitly (local development only).
	APIKeys         map[string]string
	APIAuthDisabled bool

	// MetricsAddr serves /metrics on its own listener (internal network
	// only, no API key). Empty disables it.
	MetricsAddr string
}

// Load reads configuration from the environment. It returns an error if any
// required variable is absent or any value is invalid.
func Load() (*Config, error) {
	cfg := &Config{}

	cfg.Addr = getEnv("HTTP_ADDR", ":8080")
	cfg.MetricsAddr = getEnv("METRICS_ADDR", ":9091")
	if cfg.MetricsAddr != "" && cfg.MetricsAddr == cfg.Addr {
		return nil, fmt.Errorf("config: METRICS_ADDR must differ from HTTP_ADDR: metrics are not served on the public listener")
	}

	rawLevel := getEnv("LOG_LEVEL", "info")
	if err := cfg.LogLevel.UnmarshalText([]byte(rawLevel)); err != nil {
		return nil, fmt.Errorf("config: invalid LOG_LEVEL %q: %w", rawLevel, err)
	}

	var ok bool
	cfg.DatabaseURL, ok = os.LookupEnv("DATABASE_URL")
	if !ok {
		return nil, fmt.Errorf("config: DATABASE_URL is required")
	}

	raw := getEnv("ALLOWED_SERVICES", "order-service,payment-service,inventory-service")
	cfg.AllowedServices = strings.Split(raw, ",")

	rawWindow := getEnv("MAX_WINDOW", "1h")
	var err error
	cfg.MaxWindow, err = time.ParseDuration(rawWindow)
	if err != nil {
		return nil, fmt.Errorf("config: invalid MAX_WINDOW %q: %w", rawWindow, err)
	}

	ints := []struct {
		key, def string
		min      int
		dst      *int
	}{
		{"WORKER_CONCURRENCY", "4", 1, &cfg.WorkerConcurrency},
		{"WORKER_MAX_ATTEMPTS", "3", 1, &cfg.WorkerMaxAttempts},
		{"LOKI_MAX_RETRIES", "3", 0, &cfg.LokiMaxRetries},
		{"LOKI_PAGE_SIZE", "1000", 1, &cfg.LokiPageSize},
		{"LOKI_MAX_LINES", "5000", 1, &cfg.LokiMaxLines},
		{"FETCH_CONCURRENCY", "4", 1, &cfg.FetchConcurrency},
		{"DISCOVERY_TOP_N", "3", 1, &cfg.DiscoveryTopN},
		{"LLM_MAX_EVIDENCE_CHARS", "48000", 1000, &cfg.LLMMaxEvidenceChars},
		{"LLM_MAX_LINE_CHARS", "1000", 100, &cfg.LLMMaxLineChars},
		{"LLM_MAX_RETRIES", "2", 0, &cfg.LLMMaxRetries},
		{"LLM_RPM", "5", 0, &cfg.LLMRPM},
		{"LLM_MAX_OUTPUT_TOKENS", "8192", 256, &cfg.LLMMaxOutputTokens},
	}
	for _, n := range ints {
		raw := getEnv(n.key, n.def)
		v, err := strconv.Atoi(raw)
		if err != nil || v < n.min {
			return nil, fmt.Errorf("config: %s must be an integer >= %d, got %q", n.key, n.min, raw)
		}
		*n.dst = v
	}

	durations := []struct {
		key, def string
		dst      *time.Duration
	}{
		{"WORKER_POLL_INTERVAL", "1s", &cfg.WorkerPollInterval},
		{"WORKER_JOB_TIMEOUT", "5m", &cfg.WorkerJobTimeout},
		{"WORKER_SHUTDOWN_GRACE", "20s", &cfg.WorkerShutdownGrace},
		{"REAPER_INTERVAL", "30s", &cfg.ReaperInterval},
		{"LOKI_TIMEOUT", "10s", &cfg.LokiTimeout},
		{"LLM_TIMEOUT", "120s", &cfg.LLMTimeout},
		{"GRAFANA_WEBHOOK_MAX_SKEW", "5m", &cfg.GrafanaWebhookMaxSkew},
		{"ALERT_LOOKBACK", "10m", &cfg.AlertLookback},
	}
	for _, d := range durations {
		raw := getEnv(d.key, d.def)
		v, err := time.ParseDuration(raw)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("config: %s must be a positive duration, got %q", d.key, raw)
		}
		*d.dst = v
	}

	cfg.LokiURL = getEnv("LOKI_URL", "http://localhost:3100")
	if u, err := url.Parse(cfg.LokiURL); err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("config: LOKI_URL must be an absolute URL, got %q", cfg.LokiURL)
	}

	cfg.ServiceDependencies, err = ParseDependencies(
		getEnv("SERVICE_DEPENDENCIES", "order-service:payment-service|inventory-service"),
		cfg.AllowedServices)
	if err != nil {
		return nil, fmt.Errorf("config: SERVICE_DEPENDENCIES: %w", err)
	}

	if cfg.BaselineWindow, err = time.ParseDuration(getEnv("BASELINE_WINDOW", "1h")); err != nil || cfg.BaselineWindow < 0 {
		return nil, fmt.Errorf("config: BASELINE_WINDOW must be a duration >= 0 (0 turns it off)")
	}
	cfg.APIKeys, err = parseAPIKeys(os.Getenv("API_KEYS"))
	if err != nil {
		return nil, fmt.Errorf("config: API_KEYS: %w", err)
	}
	if cfg.APIAuthDisabled, err = strconv.ParseBool(getEnv("API_AUTH_DISABLED", "false")); err != nil {
		return nil, fmt.Errorf("config: API_AUTH_DISABLED: %w", err)
	}
	// Fail closed: forgetting to configure keys must not open the API.
	if len(cfg.APIKeys) == 0 && !cfg.APIAuthDisabled {
		return nil, fmt.Errorf("config: API_KEYS is required (generate one with: go run ./cmd/apikey -client <name>); " +
			"set API_AUTH_DISABLED=true only for local development")
	}

	cfg.GrafanaWebhookSecret = os.Getenv("GRAFANA_WEBHOOK_SECRET")
	if s := cfg.GrafanaWebhookSecret; s != "" && len(s) < 16 {
		return nil, fmt.Errorf("config: GRAFANA_WEBHOOK_SECRET must be at least 16 characters")
	}
	cfg.GrafanaWebhookSignatureHeader = getEnv("GRAFANA_WEBHOOK_SIGNATURE_HEADER", "X-Grafana-Alerting-Signature")
	cfg.GrafanaWebhookTimestampHeader = getEnv("GRAFANA_WEBHOOK_TIMESTAMP_HEADER", "X-Grafana-Alerting-Timestamp")
	cfg.AlertServiceLabel = getEnv("ALERT_SERVICE_LABEL", "service")

	cfg.LLMProvider = getEnv("LLM_PROVIDER", "mock")
	cfg.LLMModel = getEnv("LLM_MODEL", "gemini-3.6-flash")
	cfg.GeminiAPIKey = os.Getenv("GEMINI_API_KEY")
	cfg.GeminiBaseURL = getEnv("GEMINI_BASE_URL", "https://generativelanguage.googleapis.com/v1beta")
	switch cfg.LLMProvider {
	case "mock":
	case "gemini":
		if cfg.GeminiAPIKey == "" {
			return nil, fmt.Errorf("config: GEMINI_API_KEY is required when LLM_PROVIDER=gemini")
		}
		// Two calls (answer + repair), each up to LLMTimeout, must fit in
		// one job attempt, or every slow answer would time the job out.
		if 2*cfg.LLMTimeout >= cfg.WorkerJobTimeout {
			return nil, fmt.Errorf("config: WORKER_JOB_TIMEOUT (%s) must exceed twice LLM_TIMEOUT (%s)",
				cfg.WorkerJobTimeout, cfg.LLMTimeout)
		}
	default:
		return nil, fmt.Errorf("config: LLM_PROVIDER must be \"mock\" or \"gemini\", got %q", cfg.LLMProvider)
	}

	return cfg, nil
}

// ParseDependencies parses "caller:callee1|callee2;caller2:callee3" into a
// call graph. Every service must be in allowed: a typo here would silently
// disable the call-graph rules, so it fails at startup instead.
func ParseDependencies(raw string, allowed []string) (map[string][]string, error) {
	graph := make(map[string][]string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return graph, nil
	}
	known := func(s string) error {
		if !slices.Contains(allowed, s) {
			return fmt.Errorf("unknown service %q (not in ALLOWED_SERVICES)", s)
		}
		return nil
	}
	for entry := range strings.SplitSeq(raw, ";") {
		caller, callees, found := strings.Cut(strings.TrimSpace(entry), ":")
		caller = strings.TrimSpace(caller)
		if !found || caller == "" || strings.TrimSpace(callees) == "" {
			return nil, fmt.Errorf("entry %q: want caller:callee1|callee2", entry)
		}
		if err := known(caller); err != nil {
			return nil, err
		}
		if _, dup := graph[caller]; dup {
			return nil, fmt.Errorf("caller %q listed twice", caller)
		}
		for callee := range strings.SplitSeq(callees, "|") {
			callee = strings.TrimSpace(callee)
			if err := known(callee); err != nil {
				return nil, err
			}
			if callee == caller {
				return nil, fmt.Errorf("service %q cannot call itself", caller)
			}
			if !slices.Contains(graph[caller], callee) {
				graph[caller] = append(graph[caller], callee)
			}
		}
	}
	return graph, nil
}

// LogValue implements slog.LogValuer so that logging cfg never leaks secrets.
func (c *Config) LogValue() slog.Value {
	lokiURL := "[invalid]"
	if u, err := url.Parse(c.LokiURL); err == nil {
		lokiURL = u.Redacted() // hides a password if one is embedded
	}
	return slog.GroupValue(
		slog.String("addr", c.Addr),
		slog.String("log_level", c.LogLevel.String()),
		slog.String("database_url", "[redacted]"),
		slog.Any("allowed_services", c.AllowedServices),
		// Durations as strings: the JSON handler would print raw nanoseconds.
		slog.String("max_window", c.MaxWindow.String()),
		slog.Int("worker_concurrency", c.WorkerConcurrency),
		slog.String("worker_poll_interval", c.WorkerPollInterval.String()),
		slog.String("worker_job_timeout", c.WorkerJobTimeout.String()),
		slog.Int("worker_max_attempts", c.WorkerMaxAttempts),
		slog.String("worker_shutdown_grace", c.WorkerShutdownGrace.String()),
		slog.String("reaper_interval", c.ReaperInterval.String()),
		slog.String("loki_url", lokiURL),
		slog.String("loki_timeout", c.LokiTimeout.String()),
		slog.Int("loki_max_retries", c.LokiMaxRetries),
		slog.Int("loki_page_size", c.LokiPageSize),
		slog.Int("loki_max_lines", c.LokiMaxLines),
		slog.Int("fetch_concurrency", c.FetchConcurrency),
		slog.Int("discovery_top_n", c.DiscoveryTopN),
		slog.String("baseline_window", c.BaselineWindow.String()),
		slog.Any("service_dependencies", c.ServiceDependencies),
		slog.String("llm_provider", c.LLMProvider),
		slog.String("llm_model", c.LLMModel),
		slog.String("llm_timeout", c.LLMTimeout.String()),
		slog.Int("llm_max_retries", c.LLMMaxRetries),
		slog.Int("llm_rpm", c.LLMRPM),
		slog.Int("llm_max_output_tokens", c.LLMMaxOutputTokens),
		slog.Bool("gemini_api_key_set", c.GeminiAPIKey != ""),
		slog.Int("llm_max_evidence_chars", c.LLMMaxEvidenceChars),
		slog.Int("llm_max_line_chars", c.LLMMaxLineChars),
		slog.Bool("grafana_webhook_enabled", c.GrafanaWebhookSecret != ""),
		slog.String("grafana_webhook_max_skew", c.GrafanaWebhookMaxSkew.String()),
		slog.String("alert_lookback", c.AlertLookback.String()),
		slog.String("alert_service_label", c.AlertServiceLabel),
		slog.Bool("api_auth_disabled", c.APIAuthDisabled),
		slog.String("metrics_addr", c.MetricsAddr),
		slog.Any("api_clients", c.apiClients()),
	)
}

// apiClients lists client IDs only; even key hashes stay out of logs.
func (c *Config) apiClients() []string {
	var out []string
	for _, client := range c.APIKeys {
		if !slices.Contains(out, client) {
			out = append(out, client)
		}
	}
	slices.Sort(out)
	return out
}

var (
	clientIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	sha256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// parseAPIKeys reads "client:sha256hex,client:sha256hex". A client may
// have several keys, so a key can be rotated without downtime: add the
// new one, move callers over, then remove the old.
func parseAPIKeys(s string) (map[string]string, error) {
	keys := make(map[string]string)
	for entry := range strings.SplitSeq(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		client, hash, ok := strings.Cut(entry, ":")
		if !ok || !clientIDRe.MatchString(client) || !sha256Re.MatchString(hash) {
			// The entry itself is not echoed: it might be a raw key pasted
			// by mistake.
			return nil, fmt.Errorf("entry %d: want client:sha256hex (client 1-64 of A-Z a-z 0-9 . _ -, hash 64 lowercase hex)", len(keys)+1)
		}
		if other, dup := keys[hash]; dup {
			return nil, fmt.Errorf("the same key is configured for %q and %q", other, client)
		}
		keys[hash] = client
	}
	return keys, nil
}

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}
