package middleware

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBearerToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		header, want string
		ok           bool
	}{
		{"Bearer iq_abc", "iq_abc", true},
		{"bearer iq_abc", "iq_abc", true},
		{"Bearer   iq_abc  ", "iq_abc", true},
		{"Bearer ", "", false},
		{"Bearer", "", false},
		{"Basic iq_abc", "", false},
		{"iq_abc", "", false},
		{"", "", false},
		{"Bearer " + strings.Repeat("x", maxAPIKeyLen+1), "", false},
	}
	for _, tt := range tests {
		got, ok := bearerToken(tt.header)
		if got != tt.want || ok != tt.ok {
			t.Errorf("bearerToken(%q) = %q, %v; want %q, %v", tt.header, got, ok, tt.want, tt.ok)
		}
	}
}

// Not parallel: it replaces the default logger.
func TestRequireAPIKeyIdentifiesClient(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var seen string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = ClientIDFromContext(r.Context())
	})
	h := Chain(inner, AccessLog, RequireAPIKey(map[string]string{HashAPIKey("iq_good"): "ops-bot"}))

	for _, tc := range []struct {
		auth       string
		wantStatus int
		wantClient string
	}{
		{"Bearer iq_good", http.StatusOK, "ops-bot"},
		{"Bearer iq_bad", http.StatusUnauthorized, ""},
	} {
		seen, logs = "", bytes.Buffer{}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/incidents", nil)
		req.Header.Set("Authorization", tc.auth)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus || seen != tc.wantClient {
			t.Errorf("%s: status %d client %q, want %d %q", tc.auth, rec.Code, seen, tc.wantStatus, tc.wantClient)
		}
		logged := strings.Contains(logs.String(), `"client_id":"ops-bot"`)
		if logged != (tc.wantClient != "") {
			t.Errorf("%s: access log = %s", tc.auth, logs.String())
		}
		if strings.Contains(logs.String(), "iq_good") || strings.Contains(logs.String(), "iq_bad") {
			t.Errorf("a key reached the log: %s", logs.String())
		}
	}
}
