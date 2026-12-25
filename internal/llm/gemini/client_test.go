package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ayushk179/incidentiq/internal/investigation"
)

// fakeGemini answers each request with the next scripted response and
// records the requests.
type fakeGemini struct {
	mu        sync.Mutex
	responses []fakeResponse
	requests  []recorded
}

type fakeResponse struct {
	status int
	body   string
}

type recorded struct {
	path, query, key string
	body             generateRequest
}

func (f *fakeGemini) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body generateRequest
	_ = json.Unmarshal(raw, &body)

	f.mu.Lock()
	f.requests = append(f.requests, recorded{r.URL.Path, r.URL.RawQuery, r.Header.Get("x-goog-api-key"), body})
	resp := f.responses[min(len(f.requests), len(f.responses))-1] // the last one repeats
	f.mu.Unlock()

	w.WriteHeader(resp.status)
	_, _ = io.WriteString(w, resp.body)
}

func (f *fakeGemini) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// newTestClient talks to a fake server; waits are recorded, not slept.
func newTestClient(t *testing.T, responses ...fakeResponse) (*Client, *fakeGemini, *[]time.Duration) {
	t.Helper()
	fake := &fakeGemini{responses: responses}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	c, err := New(Config{BaseURL: srv.URL, APIKey: "test-key", Model: "models/gemini-test", MaxRetries: 2}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return true
	}
	return c, fake, &waits
}

func input() investigation.AnalysisInput {
	return investigation.AnalysisInput{Prompt: investigation.Prompt{System: "SYSTEM RULES", User: "USER PROMPT"}}
}

func okBody(text string) string {
	b, _ := json.Marshal(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{
				map[string]any{"text": "considering the chain...", "thought": true},
				map[string]any{"text": text[:len(text)/2]},
				map[string]any{"text": text[len(text)/2:]},
			}},
			"finishReason": "STOP",
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 1200, "candidatesTokenCount": 300, "thoughtsTokenCount": 450},
	})
	return string(b)
}

func errBody(code int, status, message string, details ...string) string {
	return fmt.Sprintf(`{"error":{"code":%d,"message":%q,"status":%q,"details":[%s]}}`,
		code, message, status, strings.Join(details, ","))
}

const (
	retryInfo2s   = `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2s"}`
	retryInfo120s = `{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"120s"}`
	perMinute     = `{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProjectPerModel-FreeTier"}]}`
	perDay        = `{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier"}]}`
)

func TestAnalyzeRequestAndResponse(t *testing.T) {
	t.Parallel()
	c, fake, _ := newTestClient(t, fakeResponse{200, okBody(`{"verdict":"NO_FAILURE_DETECTED"}`)})

	an, err := c.Analyze(context.Background(), input())
	if err != nil {
		t.Fatal(err)
	}
	if an.Output != `{"verdict":"NO_FAILURE_DETECTED"}` {
		t.Errorf("output = %q (parts joined, thought part skipped)", an.Output)
	}
	if *an.PromptTokens != 1200 || *an.CompletionTokens != 750 {
		t.Errorf("tokens = %d/%d, want 1200/750 (answer + thinking)", *an.PromptTokens, *an.CompletionTokens)
	}

	r := fake.requests[0]
	if r.path != "/models/gemini-test:generateContent" {
		t.Errorf("path = %s (the models/ prefix must not be doubled)", r.path)
	}
	if r.key != "test-key" || strings.Contains(r.query, "key") {
		t.Errorf("key header = %q, query = %q: the key belongs in the header only", r.key, r.query)
	}
	b := r.body
	if b.SystemInstruction == nil || b.SystemInstruction.Parts[0].Text != "SYSTEM RULES" {
		t.Errorf("system instruction = %+v", b.SystemInstruction)
	}
	if len(b.Contents) != 1 || b.Contents[0].Role != "user" || b.Contents[0].Parts[0].Text != "USER PROMPT" {
		t.Errorf("contents = %+v", b.Contents)
	}
	if g := b.GenerationConfig; g.ResponseMIMEType != "application/json" || g.ResponseSchema == nil || g.MaxOutputTokens != 8192 {
		t.Errorf("generation config = %+v", g)
	}
}

func TestAnalyzeRepairConversation(t *testing.T) {
	t.Parallel()
	c, fake, _ := newTestClient(t, fakeResponse{200, okBody(`{"fixed":true}`)})
	in := input()
	in.Repair = &investigation.Repair{
		Previous: `{"bad":true}`,
		Problems: []investigation.Problem{{Field: "hypotheses[0].evidenceIds[0]", Issue: `"L999" is not a line ID`}},
	}
	if _, err := c.Analyze(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	cs := fake.requests[0].body.Contents
	if len(cs) != 3 || cs[0].Role != "user" || cs[1].Role != "model" || cs[2].Role != "user" {
		t.Fatalf("roles = %+v, want user, model, user", cs)
	}
	if cs[1].Parts[0].Text != `{"bad":true}` || !strings.Contains(cs[2].Parts[0].Text, `"L999" is not a line ID`) {
		t.Errorf("repair turn = %q / %q", cs[1].Parts[0].Text, cs[2].Parts[0].Text)
	}
}

func TestAnalyzeErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		responses []fakeResponse
		ok        bool            // Analyze succeeds in the end
		requests  int             // how many requests were made
		permanent bool            // as the worker will see it
		waits     []time.Duration // nil: don't check
		errText   string
		outcomes  string // recorded ProviderCall outcomes, comma-separated
	}{
		{name: "bad request", responses: []fakeResponse{{400, errBody(400, "INVALID_ARGUMENT", "schema rejected")}},
			requests: 1, permanent: true, errText: "HTTP 400 INVALID_ARGUMENT: schema rejected", outcomes: "http_400"},
		{name: "bad key", responses: []fakeResponse{{403, errBody(403, "PERMISSION_DENIED", "API key not valid")}},
			requests: 1, permanent: true},
		{name: "unknown model", responses: []fakeResponse{{404, errBody(404, "NOT_FOUND", "model not found")}},
			requests: 1, permanent: true},
		{name: "daily quota", responses: []fakeResponse{{429, errBody(429, "RESOURCE_EXHAUSTED", "quota", perDay, retryInfo2s)}},
			requests: 1, permanent: true, errText: "daily quota exhausted", outcomes: "quota_day"},
		{name: "per-minute quota waits the server's delay", responses: []fakeResponse{
			{429, errBody(429, "RESOURCE_EXHAUSTED", "quota", perMinute, retryInfo2s)}, {200, okBody(`{}`)}},
			ok: true, requests: 2, waits: []time.Duration{2 * time.Second}, outcomes: "rate_limited,ok"},
		{name: "server asks to wait too long", responses: []fakeResponse{{429, errBody(429, "RESOURCE_EXHAUSTED", "quota", perMinute, retryInfo120s)}},
			requests: 1, permanent: false, waits: []time.Duration{}},
		{name: "server errors exhaust retries", responses: []fakeResponse{{503, errBody(503, "UNAVAILABLE", "overloaded")}},
			requests: 3, permanent: false, errText: "giving up after 3 requests", outcomes: "http_503,http_503,http_503"},
		{name: "server error then success", responses: []fakeResponse{{500, "oops"}, {200, okBody(`{}`)}}, ok: true, requests: 2, outcomes: "http_500,ok"},
		{name: "prompt blocked", responses: []fakeResponse{{200, `{"promptFeedback":{"blockReason":"SAFETY"}}`}},
			requests: 1, permanent: true, errText: "blocked by content filter: SAFETY", outcomes: "blocked"},
		{name: "answer blocked", responses: []fakeResponse{{200, `{"candidates":[{"finishReason":"PROHIBITED_CONTENT"}]}`}},
			requests: 1, permanent: true},
		{name: "no candidates", responses: []fakeResponse{{200, `{"candidates":[]}`}}, requests: 1, errText: "no candidates", outcomes: "bad_response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, fake, waits := newTestClient(t, tt.responses...)
			an, err := c.Analyze(context.Background(), input())

			if got := fake.count(); got != tt.requests {
				t.Errorf("requests = %d, want %d", got, tt.requests)
			}
			// Every request is recorded, on success and on failure.
			var calls []investigation.ProviderCall
			var ce *investigation.CallsError
			switch {
			case err == nil:
				calls = an.Calls
			case errors.As(err, &ce):
				calls = ce.Calls
			}
			if len(calls) != tt.requests {
				t.Errorf("recorded %d calls, want %d", len(calls), tt.requests)
			}
			if tt.outcomes != "" {
				var got []string
				for _, c := range calls {
					got = append(got, c.Outcome)
				}
				if strings.Join(got, ",") != tt.outcomes {
					t.Errorf("outcomes = %v, want %s", got, tt.outcomes)
				}
			}
			if tt.waits != nil && fmt.Sprint(*waits) != fmt.Sprint(tt.waits) {
				t.Errorf("waits = %v, want %v", *waits, tt.waits)
			}
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want success: %v", err, tt.ok)
			}
			if err == nil {
				return
			}
			// What the worker does: look for Permanent() through the wrapping.
			wrapped := fmt.Errorf("analyze with gemini: %w", err)
			var p interface{ Permanent() bool }
			if got := errors.As(wrapped, &p) && p.Permanent(); got != tt.permanent {
				t.Errorf("permanent = %v, want %v (err %v)", got, tt.permanent, err)
			}
			if tt.errText != "" && !strings.Contains(err.Error(), tt.errText) {
				t.Errorf("err = %v, want it to mention %q", err, tt.errText)
			}
			if strings.Contains(err.Error(), "test-key") {
				t.Errorf("error leaks the API key: %v", err)
			}
		})
	}
}

// A request that outlives LLM_TIMEOUT is a "timeout"; one cut short by the
// caller's deadline (the job) is "cancelled". The difference tells whether
// to raise LLM_TIMEOUT or the job timeout.
func TestAnalyzeRecordsTimeouts(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server notices a client disconnect (and cancels r.Context())
		// only after the body is read, so drain it first.
		_, _ = io.Copy(io.Discard, r.Body)
		select { // never answers
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{BaseURL: srv.URL, APIKey: "test-key", Timeout: 20 * time.Millisecond, MaxRetries: 1}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	c.sleep = func(context.Context, time.Duration) bool { return true }

	_, err = c.Analyze(context.Background(), input())
	var ce *investigation.CallsError
	if !errors.As(err, &ce) || len(ce.Calls) != 2 || ce.Calls[0].Outcome != "timeout" || ce.Calls[1].Outcome != "timeout" {
		t.Fatalf("err = %v, want two recorded timeouts", err)
	}
	if !strings.Contains(err.Error(), "2 requests: timeout") {
		t.Errorf("error message lacks the call summary: %v", err)
	}

	c.cfg.Timeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = c.Analyze(ctx, input())
	if !errors.As(err, &ce) || len(ce.Calls) != 1 || ce.Calls[0].Outcome != "cancelled" {
		t.Fatalf("err = %v, want one cancelled call", err)
	}
}

func TestAnalyzeMaxTokensReturnsTheCutAnswer(t *testing.T) {
	t.Parallel()
	body := `{"candidates":[{"content":{"parts":[{"text":"{\"verdict\":\"ROOT"}]},"finishReason":"MAX_TOKENS"}]}`
	c, _, _ := newTestClient(t, fakeResponse{200, body})
	an, err := c.Analyze(context.Background(), input())
	if err != nil || an.Output != `{"verdict":"ROOT` {
		t.Errorf("got %v, %v: a cut answer goes to the validator, which asks for a repair", an, err)
	}
}

func TestNewRequiresKey(t *testing.T) {
	t.Parallel()
	if _, err := New(Config{}, nil); err == nil {
		t.Error("New without an API key must fail at startup")
	}
}

func TestLimiterSpacesCalls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := newLimiter(5) // one call every 12s
		start := time.Now()
		var at []time.Duration
		for range 3 {
			if err := l.wait(t.Context()); err != nil {
				t.Fatal(err)
			}
			at = append(at, time.Since(start))
		}
		if want := []time.Duration{0, 12 * time.Second, 24 * time.Second}; fmt.Sprint(at) != fmt.Sprint(want) {
			t.Errorf("calls at %v, want %v", at, want)
		}

		// After a quiet period the next call goes at once.
		time.Sleep(time.Minute)
		before := time.Now()
		_ = l.wait(t.Context())
		if d := time.Since(before); d != 0 {
			t.Errorf("waited %v after a quiet minute", d)
		}

		// A cancelled wait returns the context's error.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := l.wait(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})
}

func TestLimiterConcurrentCallers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := newLimiter(60) // one per second
		start := time.Now()
		var (
			mu sync.Mutex
			at []time.Duration
			wg sync.WaitGroup
		)
		for range 4 {
			wg.Go(func() {
				_ = l.wait(t.Context())
				mu.Lock()
				at = append(at, time.Since(start))
				mu.Unlock()
			})
		}
		wg.Wait()
		if len(at) != 4 || at[0] != 0 || at[3] != 3*time.Second {
			t.Errorf("4 concurrent callers ran at %v, want 0s..3s one second apart", at)
		}
	})
}

func TestNilLimiterNeverWaits(t *testing.T) {
	t.Parallel()
	l := newLimiter(0)
	if l != nil || l.wait(context.Background()) != nil {
		t.Error("rpm 0 means no limit")
	}
}
