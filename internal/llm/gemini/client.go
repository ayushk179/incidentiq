// Package gemini is the Google Gemini provider: it sends the context built
// by the investigation package to the generateContent REST endpoint and
// returns the model's raw JSON answer. Parsing and validating that answer
// is the investigation package's job, the same for every provider.
//
// Plain net/http, no SDK: the API is one POST, and an SDK would be a new
// dependency for little gain.
package gemini

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ayushk179/incidentiq/internal/investigation"
)

const (
	DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	DefaultModel   = "gemini-3.6-flash"

	maxBodyBytes = 8 << 20 // a report is a few KB; anything near this is wrong

	// maxRetryDelay caps how long we wait on a 429 within one attempt. A
	// longer wait is better spent by the job queue's own backoff.
	maxRetryDelay = 30 * time.Second
)

// Config holds the provider's settings.
type Config struct {
	BaseURL         string
	APIKey          string // sent in a header, never in the URL
	Model           string
	Timeout         time.Duration // per HTTP request
	MaxRetries      int           // after the first request
	RPM             int           // requests per minute for this process; 0 = no limit
	MaxOutputTokens int
	Logger          *slog.Logger // retries are logged at WARN; nil discards
}

// Client implements investigation.Provider.
type Client struct {
	cfg     Config
	http    *http.Client
	limiter *limiter

	logger *slog.Logger

	// Overridable in tests, so retries need no real waiting.
	backoffBase, backoffMax time.Duration
	sleep                   func(ctx context.Context, d time.Duration) bool
}

func New(cfg Config, httpClient *http.Client) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("gemini: API key is required")
	}
	cfg.BaseURL = strings.TrimRight(cmp.Or(cfg.BaseURL, DefaultBaseURL), "/")
	cfg.Model = strings.TrimPrefix(cmp.Or(cfg.Model, DefaultModel), "models/")
	cfg.Timeout = cmp.Or(cfg.Timeout, 120*time.Second)
	cfg.MaxOutputTokens = cmp.Or(cfg.MaxOutputTokens, 8192)
	if httpClient == nil {
		httpClient = &http.Client{} // per-request timeouts come from the context
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Client{
		cfg:         cfg,
		http:        httpClient,
		limiter:     newLimiter(cfg.RPM),
		logger:      logger.With("component", "gemini", "model", cfg.Model),
		backoffBase: time.Second,
		backoffMax:  10 * time.Second,
		sleep:       sleep,
	}, nil
}

func (c *Client) Name() string { return "gemini" }

func (c *Client) Model() string { return c.cfg.Model }

// Analyze sends the prompt (and, on a repair, the previous answer and the
// problems) and returns the model's text. Transient failures are retried
// here; errors that retrying cannot fix are marked Permanent.
func (c *Client) Analyze(ctx context.Context, in investigation.AnalysisInput) (*investigation.Analysis, error) {
	body, err := json.Marshal(c.request(in))
	if err != nil {
		return nil, fmt.Errorf("gemini: encode request: %w", err)
	}

	// Every request is recorded, so a slow or failed analysis can be
	// explained afterwards: on success the calls ride on the Analysis, on
	// failure inside a CallsError.
	var (
		calls   []investigation.ProviderCall
		lastErr error
	)
	fail := func(err error) error {
		if len(calls) == 0 {
			return err
		}
		return &investigation.CallsError{Err: err, Calls: calls}
	}
	for attempt := 0; attempt <= c.cfg.MaxRetries; attempt++ {
		var waited time.Duration
		if attempt > 0 {
			d, ok := c.retryWait(attempt, lastErr)
			if !ok {
				return nil, fail(lastErr)
			}
			if dl, has := ctx.Deadline(); has && time.Until(dl) < d {
				return nil, fail(fmt.Errorf("gemini: not enough time left to retry: %w", lastErr))
			}
			c.logger.Warn("request failed; retrying",
				"outcome", calls[len(calls)-1].Outcome, "attempt", attempt+1, "retry_in", d.Round(time.Millisecond).String())
			if !c.sleep(ctx, d) {
				return nil, fail(fmt.Errorf("gemini: %w (last error: %w)", ctx.Err(), lastErr))
			}
			waited += d
		}
		waitStart := time.Now()
		if err := c.limiter.wait(ctx); err != nil {
			return nil, fail(fmt.Errorf("gemini: waiting for the rate limit: %w", err))
		}
		waited += time.Since(waitStart)

		start := time.Now()
		an, err := c.do(ctx, body)
		calls = append(calls, investigation.ProviderCall{
			Outcome:    outcome(ctx, err),
			DurationMS: time.Since(start).Milliseconds(),
			WaitMS:     waited.Milliseconds(),
		})
		if err == nil {
			an.Calls = calls
			return an, nil
		}
		if ctx.Err() != nil {
			return nil, fail(fmt.Errorf("gemini: %w", ctx.Err()))
		}
		if !retryable(err) {
			return nil, fail(err)
		}
		lastErr = err
	}
	return nil, fail(fmt.Errorf("gemini: giving up after %d requests: %w", c.cfg.MaxRetries+1, lastErr))
}

// outcome classifies one request's result for ProviderCall.Outcome.
func outcome(ctx context.Context, err error) string {
	if err == nil {
		return "ok"
	}
	if ctx.Err() != nil {
		return "cancelled" // the caller's deadline or shutdown, not this request's timeout
	}
	var (
		ae *APIError
		be *BlockedError
		te *transportError
	)
	switch {
	case errors.As(err, &be):
		return "blocked"
	case errors.As(err, &ae):
		switch {
		case ae.DailyQuota:
			return "quota_day"
		case ae.HTTPStatus == http.StatusTooManyRequests:
			return "rate_limited"
		}
		return fmt.Sprintf("http_%d", ae.HTTPStatus)
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout" // this request's own LLM_TIMEOUT
	case errors.As(err, &te):
		return "transport"
	}
	return "bad_response"
}

// retryWait is the wait before retry `attempt`: the server's retryDelay
// if it sent one, else full-jitter backoff. ok=false: the server asks for
// longer than we are willing to wait inside one job attempt.
func (c *Client) retryWait(attempt int, lastErr error) (time.Duration, bool) {
	var ae *APIError
	if errors.As(lastErr, &ae) && ae.RetryDelay > 0 {
		return ae.RetryDelay, ae.RetryDelay <= maxRetryDelay
	}
	ceiling := c.backoffBase << (attempt - 1)
	if ceiling <= 0 || ceiling > c.backoffMax {
		ceiling = c.backoffMax
	}
	return rand.N(ceiling), true
}

// ---- request ----

type part struct {
	Text    string `json:"text"`
	Thought bool   `json:"thought,omitempty"` // a thinking summary, not the answer
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type generationConfig struct {
	ResponseMIMEType string `json:"responseMimeType"`
	ResponseSchema   any    `json:"responseSchema,omitempty"`
	MaxOutputTokens  int    `json:"maxOutputTokens,omitempty"`
}

type generateRequest struct {
	SystemInstruction *content         `json:"systemInstruction,omitempty"`
	Contents          []content        `json:"contents"`
	GenerationConfig  generationConfig `json:"generationConfig"`
}

// request builds the conversation: the prompt, and on a repair the model's
// previous answer followed by the list of problems.
func (c *Client) request(in investigation.AnalysisInput) generateRequest {
	contents := []content{{Role: "user", Parts: []part{{Text: in.Prompt.User}}}}
	if r := in.Repair; r != nil {
		contents = append(contents,
			content{Role: "model", Parts: []part{{Text: r.Previous}}},
			content{Role: "user", Parts: []part{{Text: investigation.RepairPrompt(r.Problems)}}},
		)
	}
	return generateRequest{
		SystemInstruction: &content{Parts: []part{{Text: in.Prompt.System}}},
		Contents:          contents,
		GenerationConfig: generationConfig{
			ResponseMIMEType: "application/json",
			ResponseSchema:   reportSchema,
			MaxOutputTokens:  c.cfg.MaxOutputTokens,
		},
	}
}

// ---- response ----

type generateResponse struct {
	Candidates []struct {
		Content      content `json:"content"`
		FinishReason string  `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

// blockedFinish are finish reasons where the model refused or was stopped
// by a filter. The same evidence would be refused again.
var blockedFinish = map[string]bool{
	"SAFETY": true, "RECITATION": true, "BLOCKLIST": true,
	"PROHIBITED_CONTENT": true, "SPII": true,
}

// do performs one HTTP request under its own timeout.
func (c *Client) do(ctx context.Context, body []byte) (*investigation.Analysis, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	u := c.cfg.BaseURL + "/models/" + url.PathEscape(c.cfg.Model) + ":generateContent"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("gemini: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", c.cfg.APIKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &transportError{err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, &transportError{err: fmt.Errorf("read body: %w", err)}
	}
	if len(raw) > maxBodyBytes {
		return nil, fmt.Errorf("gemini: response exceeds %d bytes", maxBodyBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseAPIError(resp.StatusCode, raw)
	}

	var gr generateResponse
	if err := json.Unmarshal(raw, &gr); err != nil {
		return nil, fmt.Errorf("gemini: decode response: %w", err)
	}
	if pf := gr.PromptFeedback; pf != nil && pf.BlockReason != "" {
		return nil, &BlockedError{Reason: pf.BlockReason}
	}
	if len(gr.Candidates) == 0 {
		return nil, errors.New("gemini: response has no candidates")
	}
	cand := gr.Candidates[0]
	if blockedFinish[cand.FinishReason] {
		return nil, &BlockedError{Reason: cand.FinishReason}
	}

	// MAX_TOKENS falls through: the cut-off JSON fails validation, which
	// triggers the repair turn.
	var text strings.Builder
	for _, p := range cand.Content.Parts {
		if !p.Thought {
			text.WriteString(p.Text)
		}
	}
	usage := gr.UsageMetadata
	prompt := usage.PromptTokenCount
	completion := usage.CandidatesTokenCount + usage.ThoughtsTokenCount // thinking is billed as output
	return &investigation.Analysis{Output: text.String(), PromptTokens: &prompt, CompletionTokens: &completion}, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
