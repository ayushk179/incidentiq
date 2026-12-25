package investigation

import (
	"maps"
	"testing"
)

func TestRedactText(t *testing.T) {
	t.Parallel()
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTYifQ.c2lnbmF0dXJlLXZhbHVl"
	tests := []struct {
		name   string
		in     string
		want   string
		counts map[string]int
	}{
		{"email", "notify alice.smith+ops@example.co.in failed", "notify [REDACTED:email] failed", map[string]int{"email": 1}},
		{"jwt is a jwt, not a secret", "token " + jwt, "token [REDACTED:jwt]", map[string]int{"jwt": 1}},
		{"bearer keeps the scheme", "Authorization: Bearer abcdef123456.xyz", "Authorization: Bearer [REDACTED:credential]", map[string]int{"credential": 1}},
		{"url credentials keep the scheme and host", "dial postgres://app:s3cret@db:5432/x", "dial postgres://[REDACTED:credential]@db:5432/x", map[string]int{"credential": 1}},
		{"key=value", "login password=hunter2 user=bob", "login password=[REDACTED:secret] user=bob", map[string]int{"secret": 1}},
		{"json key keeps quotes", `{"api_key": "sk-123", "n": 1}`, `{"api_key": "[REDACTED:secret]", "n": 1}`, map[string]int{"secret": 1}},
		{"suffix key", "request_token=abc123", "request_token=[REDACTED:secret]", map[string]int{"secret": 1}},
		{"visa", "card 4111111111111111 declined", "card [REDACTED:card] declined", map[string]int{"card": 1}},
		{"grouped card", "card 4111 1111 1111 1111 declined", "card [REDACTED:card] declined", map[string]int{"card": 1}},
		{"amex", "pan=378282246310005", "pan=[REDACTED:card]", map[string]int{"card": 1}},
		// Things that must survive: they are the evidence.
		{"bad luhn kept", "order 4111111111111112", "order 4111111111111112", nil},
		{"13 digits failing luhn kept", "batch 2026122512580", "batch 2026122512580", nil},
		{"unix nanos kept (start with 1)", "at 1766667484724378147", "at 1766667484724378147", nil},
		{"request id kept", "req-scenario-ord-A001-125759", "req-scenario-ord-A001-125759", nil},
		{"uuid kept", "id 0fe5ccb1-8f64-4ea9-98c2-e3b49e519bac", "id 0fe5ccb1-8f64-4ea9-98c2-e3b49e519bac", nil},
		{"tokens count kept", "max_tokens=500 used", "max_tokens=500 used", nil},
		{"error text kept", `Post "http://payment-service:8082/payment": context deadline exceeded`,
			`Post "http://payment-service:8082/payment": context deadline exceeded`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			counts := map[string]int{}
			if got := redactText(tt.in, counts); got != tt.want {
				t.Errorf("redactText(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
			if tt.counts == nil {
				tt.counts = map[string]int{}
			}
			if !maps.Equal(counts, tt.counts) {
				t.Errorf("counts = %v, want %v", counts, tt.counts)
			}
		})
	}
}

func TestSensitiveKey(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]bool{
		"password": true, "db_password": true, "Authorization": true, "X-Api-Key": true,
		"session.cookie": true, "card_number": true, "cvv": true,
		"order_id": false, "amount": false, "error": false, "item": false, "reason": false,
	} {
		if got := sensitiveKey(key); got != want {
			t.Errorf("sensitiveKey(%q) = %v, want %v", key, got, want)
		}
	}
}
