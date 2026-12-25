// Package loki is a small client for Grafana Loki's query_range API, with
// pagination, per-attempt timeouts, bounded retries and a line budget.
package loki

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// maxBodyBytes caps how much of one response we read. Loki output is
	// untrusted input; a runaway response must not exhaust memory.
	maxBodyBytes = 32 << 20 // 32 MiB

	// maxPageSize is Loki's default max_entries_limit_per_query; asking for
	// more makes Loki reject the request.
	maxPageSize = 5000

	backoffBase = 200 * time.Millisecond
	backoffMax  = 5 * time.Second
)

// Config controls the client. Zero values get the defaults from DefaultConfig.
type Config struct {
	BaseURL    string        // e.g. http://localhost:3100
	Timeout    time.Duration // per HTTP attempt; the overall budget comes from ctx
	MaxRetries int           // retries after the first attempt, per page
	PageSize   int           // lines per request, at most 5000
	MaxLines   int           // line budget per QueryRange call
}

func DefaultConfig() Config {
	return Config{
		BaseURL:    "http://localhost:3100",
		Timeout:    10 * time.Second,
		MaxRetries: 3,
		PageSize:   1000,
		MaxLines:   5000,
	}
}

// Client queries Loki. It is safe for concurrent use; share one per process
// so connections are pooled (like one shared RestTemplate/OkHttpClient).
type Client struct {
	cfg  Config
	http *http.Client

	// Retry backoff bounds; fields rather than constants only so tests can
	// shrink them.
	backoffBase, backoffMax time.Duration
}

// New returns a client. httpClient may be nil, in which case a client with
// no global timeout is used: timeouts are applied per attempt via context.
func New(cfg Config, httpClient *http.Client) *Client {
	def := DefaultConfig()
	if cfg.BaseURL == "" {
		cfg.BaseURL = def.BaseURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = def.Timeout
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.PageSize <= 0 {
		cfg.PageSize = def.PageSize
	}
	cfg.PageSize = min(cfg.PageSize, maxPageSize)
	if cfg.MaxLines <= 0 {
		cfg.MaxLines = def.MaxLines
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{cfg: cfg, http: httpClient, backoffBase: backoffBase, backoffMax: backoffMax}
}

// Entry is one log line.
type Entry struct {
	Timestamp time.Time
	Labels    map[string]string // the stream's labels (service, level)
	Line      string            // raw line; parsed later by correlation

	stream string // canonical form of Labels, for ordering and dedup
}

// Result is the outcome of a QueryRange call.
type Result struct {
	Query   string  // the LogQL that was run, for the coverage record
	Entries []Entry // chronological
	Pages   int     // successful HTTP requests, including discarded full pages

	// Truncated: the line budget (MaxLines) was reached and more lines
	// existed. Not an error: it is recorded so the report can say so.
	Truncated bool
	// SkippedSameTimestamp: more than PageSize lines shared one nanosecond
	// timestamp, so the window could not be split further and some lines
	// with that timestamp may be missing.
	SkippedSameTimestamp bool
}

// APIError is a non-200 response from Loki.
type APIError struct {
	Status     int
	Body       string        // truncated snippet
	RetryAfter time.Duration // from a Retry-After header, if any
}

func (e *APIError) Error() string {
	return fmt.Sprintf("loki: HTTP %d: %s", e.Status, e.Body)
}

// Retryable reports whether the same request may succeed later.
// 400 (bad query) and the like will fail identically every time.
func (e *APIError) Retryable() bool {
	switch e.Status {
	case http.StatusTooManyRequests, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// QueryRange fetches every line matching q, oldest first, until the window
// is exhausted or MaxLines is reached.
//
// Unlike most Go functions, on error QueryRange ALSO returns the entries
// fetched before the failure (Result.Entries may be non-empty). A partial
// set of logs is still evidence; the caller decides whether to use it and
// records the gap.
func (c *Client) QueryRange(ctx context.Context, q Query) (Result, error) {
	logql, err := q.LogQL()
	if err != nil {
		return Result{}, err
	}
	res := Result{Query: logql}
	budget := c.cfg.MaxLines
	if q.MaxLines > 0 {
		budget = q.MaxLines
	}
	if err := c.collect(ctx, logql, q.Start, q.End, budget, &res); err != nil && !errors.Is(err, errBudgetReached) {
		return res, err
	}
	return res, nil
}

// errBudgetReached stops collection once MaxLines is exceeded. Internal
// only: QueryRange reports it as Result.Truncated, not as an error.
var errBudgetReached = errors.New("line budget reached")

// collect appends every line in [start, end) to res, in time order.
//
// Why bisection instead of a "next page starts at the last timestamp"
// cursor: when Loki truncates a response at `limit`, the lines it keeps are
// NOT guaranteed to be the earliest ones. Its query frontend splits queries
// into time slices (split_queries_by_interval) and fills the last slice
// stream by stream, so a full page can skip earlier lines of another
// stream, and a cursor would jump over them silently (seen against Loki
// 3.0; see TestLivePaginationMatchesSinglePage).
//
// The one thing a response does guarantee: fewer than `limit` lines means
// nothing was cut, so the page is complete. So a full page is never
// trusted; the window is halved and each half fetched, earlier half first.
// Halves don't overlap, so no deduplication is needed.
func (c *Client) collect(ctx context.Context, logql string, start, end time.Time, budget int, res *Result) error {
	page, err := c.fetchPage(ctx, logql, start, end, c.cfg.PageSize)
	if err != nil {
		return err
	}
	res.Pages++

	if len(page) < c.cfg.PageSize {
		return res.add(page, budget) // complete: nothing was cut
	}

	span := end.Sub(start)
	if span <= time.Nanosecond {
		// A full page inside a single nanosecond: every line shares one
		// timestamp and the window cannot be split further. Keep what we
		// got and record that lines may be missing.
		res.SkippedSameTimestamp = true
		return res.add(page, budget)
	}

	// Full page: discard it and split. Lines are kept only from complete
	// (non-full) pages, so their order and completeness never depend on how
	// Loki chose to truncate.
	mid := start.Add(span / 2)
	if err := c.collect(ctx, logql, start, mid, budget, res); err != nil {
		return err
	}
	return c.collect(ctx, logql, mid, end, budget, res)
}

// add appends entries until the budget is used up. It returns
// errBudgetReached when some entry did not fit, which means more lines
// existed than the budget allows.
func (r *Result) add(entries []Entry, budget int) error {
	for _, e := range entries {
		if len(r.Entries) == budget {
			r.Truncated = true
			return errBudgetReached
		}
		r.Entries = append(r.Entries, e)
	}
	return nil
}

// fetchPage performs one page request with bounded retries.
func (c *Client) fetchPage(ctx context.Context, logql string, start, end time.Time, limit int) ([]Entry, error) {
	var lastErr error
	for attempt := 0; attempt <= c.cfg.MaxRetries; attempt++ {
		if attempt > 0 {
			if !sleep(ctx, c.backoff(attempt, lastErr)) {
				return nil, fmt.Errorf("loki: %w (last error: %v)", ctx.Err(), lastErr)
			}
		}

		entries, err := c.doRequest(ctx, logql, start, end, limit)
		if err == nil {
			return entries, nil
		}
		if ctx.Err() != nil {
			// The caller's budget is gone (job timeout or shutdown): stop.
			return nil, fmt.Errorf("loki: %w", ctx.Err())
		}
		if !isRetryable(err) {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("loki: giving up after %d attempts: %w", c.cfg.MaxRetries+1, lastErr)
}

// doRequest performs a single HTTP attempt under its own timeout.
func (c *Client) doRequest(ctx context.Context, logql string, start, end time.Time, limit int) ([]Entry, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	params := url.Values{}
	params.Set("query", logql)
	params.Set("start", strconv.FormatInt(start.UnixNano(), 10))
	params.Set("end", strconv.FormatInt(end.UnixNano(), 10))
	params.Set("limit", strconv.Itoa(limit))
	params.Set("direction", "forward")
	u := c.cfg.BaseURL + "/loki/api/v1/query_range?" + params.Encode()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("loki: build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &transportError{err: err}
	}
	defer func() { _ = resp.Body.Close() }() // read-only body: nothing useful to do with a close error

	// Read one byte past the cap so an oversized body is detectable.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, &transportError{err: fmt.Errorf("read body: %w", err)}
	}
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("loki: response exceeds %d bytes", maxBodyBytes)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &APIError{
			Status:     resp.StatusCode,
			Body:       snippet(body),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	return parseStreams(body)
}

type queryResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Stream map[string]string `json:"stream"`
			Values [][2]string       `json:"values"` // [timestamp ns as string, line]
		} `json:"result"`
	} `json:"data"`
}

// parseStreams flattens Loki's per-stream arrays into one chronological list.
func parseStreams(body []byte) ([]Entry, error) {
	var qr queryResponse
	if err := json.Unmarshal(body, &qr); err != nil {
		return nil, fmt.Errorf("loki: decode response: %w", err)
	}
	if qr.Status != "success" {
		return nil, fmt.Errorf("loki: response status %q", qr.Status)
	}
	if qr.Data.ResultType != "streams" {
		return nil, fmt.Errorf("loki: unexpected result type %q (want streams)", qr.Data.ResultType)
	}

	var entries []Entry
	for _, s := range qr.Data.Result {
		key := streamKey(s.Stream)
		for _, v := range s.Values {
			ns, err := strconv.ParseInt(v[0], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("loki: bad timestamp %q: %w", v[0], err)
			}
			entries = append(entries, Entry{
				Timestamp: time.Unix(0, ns).UTC(),
				Labels:    s.Stream,
				Line:      v[1],
				stream:    key,
			})
		}
	}
	// Total, deterministic order: time, then stream, then line.
	slices.SortFunc(entries, func(a, b Entry) int {
		return cmp.Or(a.Timestamp.Compare(b.Timestamp),
			strings.Compare(a.stream, b.stream),
			strings.Compare(a.Line, b.Line))
	})
	return entries, nil
}

// streamKey renders labels canonically: {a="1",b="2"} with sorted keys.
func streamKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k + "=" + strconv.Quote(labels[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// transportError marks failures below HTTP (connection refused, reset,
// per-attempt timeout). These are worth retrying.
type transportError struct{ err error }

func (e *transportError) Error() string { return "loki: " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

func isRetryable(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *APIError
	return errors.As(err, &ae) && ae.Retryable()
}

// backoff returns the wait before retry number `attempt` (1-based):
// "full jitter", a random duration in [0, min(cap, base*2^(attempt-1))),
// so that many clients retrying together do not stampede Loki in sync.
// A server-provided Retry-After wins if longer, still capped.
func (c *Client) backoff(attempt int, lastErr error) time.Duration {
	ceiling := c.backoffBase << (attempt - 1)
	if ceiling <= 0 || ceiling > c.backoffMax { // <= 0 guards shift overflow
		ceiling = c.backoffMax
	}
	d := rand.N(ceiling)

	var ae *APIError
	if errors.As(lastErr, &ae) && ae.RetryAfter > d {
		d = min(ae.RetryAfter, c.backoffMax)
	}
	return d
}

// parseRetryAfter handles the delta-seconds form ("2") and the HTTP-date form.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}

func snippet(b []byte) string {
	const n = 256
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// sleep waits for d or until ctx is done; false means ctx ended first.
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
