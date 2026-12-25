package config

import (
	"reflect"
	"strings"
	"testing"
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

func TestLoadRejectsUnsupportedProvider(t *testing.T) {
	// t.Setenv changes process-wide state, so this test cannot be parallel.
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("LLM_PROVIDER", "openai")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "not supported yet") {
		t.Errorf("err = %v, want unsupported provider", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LokiURL != "http://localhost:3100" || cfg.LokiMaxRetries != 3 || cfg.DiscoveryTopN != 3 ||
		cfg.LLMProvider != "mock" || len(cfg.ServiceDependencies["order-service"]) != 2 ||
		cfg.LLMMaxEvidenceChars != 48000 || cfg.LLMMaxLineChars != 1000 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}
