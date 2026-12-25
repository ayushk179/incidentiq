package config

import (
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseDependencies(t *testing.T) {
	t.Parallel()
	allowed := []string{"order-service", "payment-service", "inventory-service", "gateway"}

	tests := []struct {
		name    string
		raw     string
		want    map[string][]string
		wantErr string // substring; "" means success
	}{
		{
			name: "demo default",
			raw:  "order-service:payment-service|inventory-service",
			want: map[string][]string{"order-service": {"payment-service", "inventory-service"}},
		},
		{
			name: "several callers, whitespace tolerated, duplicate callee collapsed",
			raw:  " gateway : order-service ; order-service:payment-service|payment-service ",
			want: map[string][]string{"gateway": {"order-service"}, "order-service": {"payment-service"}},
		},
		{name: "empty means no graph", raw: "  ", want: map[string][]string{}},
		{name: "unknown caller", raw: "billing:payment-service", wantErr: `unknown service "billing"`},
		{name: "unknown callee (typo)", raw: "order-service:paymnet-service", wantErr: `unknown service "paymnet-service"`},
		{name: "missing colon", raw: "order-service", wantErr: "want caller:callee1|callee2"},
		{name: "no callees", raw: "order-service:", wantErr: "want caller:callee1|callee2"},
		{name: "caller twice", raw: "gateway:order-service;gateway:payment-service", wantErr: "listed twice"},
		{name: "self call", raw: "gateway:gateway", wantErr: "cannot call itself"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseDependencies(tt.raw, allowed)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("graph = %v, want %v", got, tt.want)
			}
		})
	}
}

// t.Setenv changes process-wide state, so these tests cannot be parallel.
func TestLoadProvider(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"unknown provider", map[string]string{"LLM_PROVIDER": "openai"}, `must be "mock" or "gemini"`},
		{"gemini without key", map[string]string{"LLM_PROVIDER": "gemini"}, "GEMINI_API_KEY is required"},
		{"gemini timeouts do not fit", map[string]string{"LLM_PROVIDER": "gemini", "GEMINI_API_KEY": "k",
			"LLM_TIMEOUT": "90s", "WORKER_JOB_TIMEOUT": "3m"}, "must exceed twice LLM_TIMEOUT"},
		{"gemini ok", map[string]string{"LLM_PROVIDER": "gemini", "GEMINI_API_KEY": "k"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "postgres://x")
			t.Setenv("API_AUTH_DISABLED", "true")
			t.Setenv("GEMINI_API_KEY", "") // isolate from a developer's shell
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLogValueHidesKey(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:dbpass@db/x")
	t.Setenv("LLM_PROVIDER", "gemini")
	t.Setenv("GEMINI_API_KEY", "AIza-secret-key")
	t.Setenv("GRAFANA_WEBHOOK_SECRET", "webhook-secret-0123456789")
	t.Setenv("API_KEYS", "ops-bot:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, ci:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("starting", "config", cfg)
	if !strings.Contains(buf.String(), `"api_clients":["ci","ops-bot"]`) {
		t.Errorf("client IDs not logged: %s", buf.String())
	}
	if strings.Contains(buf.String(), "AIza-secret-key") || strings.Contains(buf.String(), "dbpass") ||
		strings.Contains(buf.String(), "webhook-secret") || strings.Contains(buf.String(), "aaaaaaaaaaaaaaaa") {
		t.Errorf("secret in log: %s", buf.String())
	}
	if !strings.Contains(buf.String(), `"gemini_api_key_set":true`) {
		t.Errorf("log should say the key is set: %s", buf.String())
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("API_AUTH_DISABLED", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LokiURL != "http://localhost:3100" || cfg.LokiMaxRetries != 3 || cfg.DiscoveryTopN != 3 ||
		cfg.LLMProvider != "mock" || len(cfg.ServiceDependencies["order-service"]) != 2 ||
		cfg.LLMMaxEvidenceChars != 48000 || cfg.LLMMaxLineChars != 1000 ||
		cfg.LLMModel != "gemini-3.6-flash" || cfg.LLMRPM != 5 || cfg.LLMTimeout != 2*time.Minute || cfg.WorkerJobTimeout != 5*time.Minute {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadAPIKeys(t *testing.T) {
	h1, h2 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tests := []struct {
		name     string
		keys     string
		disabled string
		want     map[string]string
		wantErr  string
	}{
		{"none configured: refuses to start", "", "", nil, "API_KEYS is required"},
		{"none, explicitly disabled", "", "true", map[string]string{}, ""},
		{"two clients, spaces tolerated", "ops-bot:" + h1 + " , ci:" + h2, "", map[string]string{h1: "ops-bot", h2: "ci"}, ""},
		{"one client, two keys (rotation)", "ops:" + h1 + ",ops:" + h2, "", map[string]string{h1: "ops", h2: "ops"}, ""},
		{"same key twice", "a:" + h1 + ",b:" + h1, "", nil, "same key is configured"},
		{"raw key instead of hash", "ops:iq_c2VjcmV0LWtleS12YWx1ZQ", "", nil, "want client:sha256hex"},
		{"uppercase hash", "ops:" + strings.ToUpper(h1), "", nil, "want client:sha256hex"},
		{"no client", ":" + h1, "", nil, "want client:sha256hex"},
		{"bad disabled flag", "", "maybe", nil, "API_AUTH_DISABLED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "postgres://x")
			t.Setenv("API_KEYS", tt.keys)
			t.Setenv("API_AUTH_DISABLED", tt.disabled)
			if tt.disabled == "" {
				t.Setenv("API_AUTH_DISABLED", "false")
			}
			cfg, err := Load()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "c2VjcmV0") {
					t.Errorf("error echoes the configured value: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(cfg.APIKeys, tt.want) {
				t.Errorf("keys = %v, want %v", cfg.APIKeys, tt.want)
			}
		})
	}
}

func TestLoadMetricsAddr(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("API_AUTH_DISABLED", "true")
	t.Setenv("HTTP_ADDR", ":8080")
	t.Setenv("METRICS_ADDR", ":8080")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "METRICS_ADDR must differ") {
		t.Errorf("same listener for API and metrics: err = %v", err)
	}
	t.Setenv("METRICS_ADDR", "")
	if cfg, err := Load(); err != nil || cfg.MetricsAddr != "" {
		t.Errorf("empty METRICS_ADDR should disable metrics: %v, %q", err, cfg.MetricsAddr)
	}
}
