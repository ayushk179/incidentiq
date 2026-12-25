package loki

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLoki implements the parts of query_range the client relies on:
// start inclusive, end exclusive, at most `limit` lines, results grouped by
// stream. Lines that share a timestamp keep insertion order.
//
// With splitNs == 0, a truncated response is the earliest `limit` lines
// (what one would naively expect). With splitNs > 0 it mimics what real
// Loki 3.0 was observed to do: the window is cut into splitNs-aligned
// slices, slices are used in time order, and the slice that overflows the
// limit is filled stream by stream, NOT by time. So a full page can skip
// earlier lines of one stream while including later lines of another.
type fakeLoki struct {
	mu      sync.Mutex
	lines   []fakeLine
	splitNs int64
	// failures, if set, is consulted before serving: a non-zero status for
	// request number n (0-based) makes that request fail.
	failures func(n int) (status int, delay time.Duration)
	requests atomic.Int32
	lastURL  atomic.Value // last request's query values (url.Values)
}

type fakeLine struct {
	ts     int64
	stream map[string]string
	line   string
}

var payment = map[string]string{"service": "payment-service", "level": "INFO"}

func (f *fakeLoki) add(ts int64, stream map[string]string, line string) {
	f.lines = append(f.lines, fakeLine{ts, stream, line})
}

func (f *fakeLoki) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int(f.requests.Add(1)) - 1
	f.lastURL.Store(r.URL.Query())

	if f.failures != nil {
		status, delay := f.failures(n)
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if status != 0 {
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			http.Error(w, "fake failure", status)
			return
		}
	}

	q := r.URL.Query()
	start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
	end, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))

	type stream struct {
		Stream map[string]string `json:"stream"`
		Values [][2]string       `json:"values"`
	}
	var out []*stream
	byKey := map[string]*stream{}
	for _, l := range f.pick(start, end, limit) {
		k := streamKey(l.stream)
		s, ok := byKey[k]
		if !ok {
			s = &stream{Stream: l.stream}
			byKey[k] = s
			out = append(out, s)
		}
		s.Values = append(s.Values, [2]string{strconv.FormatInt(l.ts, 10), l.line})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "success",
		"data":   map[string]any{"resultType": "streams", "result": out},
	})
}

// pick selects the lines a response carries; see the fakeLoki comment.
func (f *fakeLoki) pick(start, end int64, limit int) []fakeLine {
	f.mu.Lock()
	var in []fakeLine
	for _, l := range f.lines {
		if l.ts >= start && l.ts < end {
			in = append(in, l)
		}
	}
	f.mu.Unlock()
	slices.SortStableFunc(in, func(a, b fakeLine) int { return cmp.Compare(a.ts, b.ts) })

	if f.splitNs == 0 {
		return in[:min(limit, len(in))]
	}
	var out []fakeLine
	for len(in) > 0 && len(out) < limit {
		// Next slice: all lines in the same splitNs-aligned bucket.
		bucket := in[0].ts / f.splitNs
		n := 0
		for n < len(in) && in[n].ts/f.splitNs == bucket {
			n++
		}
		slice := in[:n]
		in = in[n:]
		if len(out)+len(slice) > limit {
			// Overflowing slice: filled stream by stream, not by time.
			slice = slices.Clone(slice)
			slices.SortStableFunc(slice, func(a, b fakeLine) int {
				return strings.Compare(streamKey(a.stream), streamKey(b.stream))
			})
			slice = slice[:limit-len(out)]
		}
		out = append(out, slice...)
	}
	return out
}

// newTestClient returns a client against srv with fast retries.
func newTestClient(srv *httptest.Server, mod func(*Config)) *Client {
	cfg := Config{BaseURL: srv.URL, Timeout: time.Second, MaxRetries: 3, PageSize: 4, MaxLines: 100}
	if mod != nil {
		mod(&cfg)
	}
	c := New(cfg, srv.Client())
	c.backoffBase, c.backoffMax = time.Millisecond, 5*time.Millisecond
	return c
}

func serve(t *testing.T, f *fakeLoki) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

// window covers timestamps [0, 1000) ns since the epoch.
var testQuery = Query{Service: "payment-service", Start: time.Unix(0, 0), End: time.Unix(0, 1000)}

func lines(r Result) []string {
	out := make([]string, len(r.Entries))
	for i, e := range r.Entries {
		out[i] = e.Line
	}
	return out
}

var infoStream = map[string]string{"service": "payment-service", "level": "INFO"}
var errorStream = map[string]string{"service": "payment-service", "level": "ERROR"}

func TestQueryRangePagination(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		timestamps    []int64 // line i is "l<i>", alternating INFO/ERROR streams
		maxLines      int
		wantLines     int
		wantPages     int // 0: not checked (depends on how often windows split)
		wantTruncated bool
		wantSkipped   bool
	}{
		{name: "fits one page", timestamps: []int64{1, 2, 3}, wantLines: 3, wantPages: 1},
		{name: "full pages force splitting", timestamps: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, wantLines: 10},
		{name: "same timestamp spread over pages", timestamps: []int64{1, 2, 3, 3, 3, 4, 5}, wantLines: 7},
		{name: "dense and sparse regions", timestamps: []int64{1, 2, 3, 4, 5, 6, 500, 998, 999}, wantLines: 9},
		// Five lines at t=1 with page size 4: even a 1ns window is full, so
		// 4 of the 5 are kept and the loss is flagged.
		{name: "more lines than a page at one timestamp", timestamps: []int64{1, 1, 1, 1, 1, 2}, wantLines: 5, wantSkipped: true},
		{name: "line budget keeps the earliest lines", timestamps: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, maxLines: 6, wantLines: 6, wantTruncated: true},
		{name: "budget exactly met is not truncation", timestamps: []int64{1, 2, 3, 4, 5, 6}, maxLines: 6, wantLines: 6},
		{name: "empty window", timestamps: nil, wantLines: 0, wantPages: 1},
	}
	// Every case must hold whether Loki truncates by time (naive) or by
	// slice-then-stream (what real Loki does).
	modes := map[string]int64{"time-ordered truncation": 0, "loki-like split truncation": 3}

	for _, tt := range tests {
		for mode, splitNs := range modes {
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				f := &fakeLoki{splitNs: splitNs}
				for i, ts := range tt.timestamps {
					stream := infoStream
					if i%2 == 1 {
						stream = errorStream
					}
					f.add(ts, stream, fmt.Sprintf("l%d", i))
				}
				c := newTestClient(serve(t, f), func(c *Config) {
					if tt.maxLines > 0 {
						c.MaxLines = tt.maxLines
					}
				})

				res, err := c.QueryRange(context.Background(), testQuery)
				if err != nil {
					t.Fatalf("QueryRange: %v", err)
				}
				if len(res.Entries) != tt.wantLines || res.Truncated != tt.wantTruncated ||
					res.SkippedSameTimestamp != tt.wantSkipped || (tt.wantPages > 0 && res.Pages != tt.wantPages) {
					t.Errorf("got lines=%d pages=%d truncated=%v skipped=%v (%v); want %d, %d, %v, %v",
						len(res.Entries), res.Pages, res.Truncated, res.SkippedSameTimestamp, lines(res),
						tt.wantLines, tt.wantPages, tt.wantTruncated, tt.wantSkipped)
				}

				// Chronological, no duplicates, and (unless the same-timestamp
				// loss was flagged) exactly the earliest wantLines lines.
				seen := map[string]bool{}
				for i, e := range res.Entries {
					if seen[e.Line] {
						t.Errorf("duplicate line %s", e.Line)
					}
					seen[e.Line] = true
					if i > 0 && e.Timestamp.Before(res.Entries[i-1].Timestamp) {
						t.Errorf("out of order at %d", i)
					}
				}
				if !tt.wantSkipped {
					for i := range tt.wantLines {
						if l := fmt.Sprintf("l%d", i); !seen[l] {
							t.Errorf("missing %s", l)
						}
					}
				}
			})
		}
	}
}

// Regression test for the bug found against real Loki: page 2 of a
// cursor-based pagination contained the rest of slice 1 plus two ERROR
// lines from slice 2, skipping three earlier INFO lines of slice 2. A
// cursor at the page's last timestamp would have lost them silently.
func TestQueryRangeLokiSplitTruncation(t *testing.T) {
	t.Parallel()
	f := &fakeLoki{splitNs: 100}
	for _, ts := range []int64{10, 20, 30, 40, 50} { // slice 1
		f.add(ts, infoStream, fmt.Sprintf("info-%d", ts))
	}
	for _, ts := range []int64{110, 120, 130} { // slice 2, early INFO
		f.add(ts, infoStream, fmt.Sprintf("info-%d", ts))
	}
	for _, ts := range []int64{140, 150} { // slice 2, later ERROR
		f.add(ts, errorStream, fmt.Sprintf("error-%d", ts))
	}

	// Show the trap: one full page of 7 is slice 1 plus the ERROR lines.
	trap := f.pick(0, 1000, 7)
	if last := trap[len(trap)-1]; last.line != "error-150" {
		t.Fatalf("fake does not reproduce Loki's truncation: last line %s", last.line)
	}

	c := newTestClient(serve(t, f), func(c *Config) { c.PageSize = 7 })
	res, err := c.QueryRange(context.Background(), testQuery)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"info-10", "info-20", "info-30", "info-40", "info-50",
		"info-110", "info-120", "info-130", "error-140", "error-150"}
	if got := lines(res); !slices.Equal(got, want) {
		t.Errorf("lines = %v\nwant    %v", got, want)
	}
}

func TestQueryRangeMergesStreams(t *testing.T) {
	t.Parallel()
	f := &fakeLoki{}
	f.add(30, payment, "c")
	f.add(10, errorStream, "a")
	f.add(20, payment, "b")

	res, err := newTestClient(serve(t, f), nil).QueryRange(context.Background(), testQuery)
	if err != nil {
		t.Fatal(err)
	}
	if got := lines(res); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("lines = %v, want [a b c] (merged by time across streams)", got)
	}
	if res.Entries[0].Labels["level"] != "ERROR" || !res.Entries[0].Timestamp.Equal(time.Unix(0, 10)) {
		t.Errorf("first entry = %+v", res.Entries[0])
	}
}

func TestQueryRangeSendsExpectedParams(t *testing.T) {
	t.Parallel()
	f := &fakeLoki{}
	c := newTestClient(serve(t, f), nil)
	q := testQuery
	q.Level = LevelError

	res, err := c.QueryRange(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	got := f.lastURL.Load().(interface{ Get(string) string })
	want := map[string]string{
		"query": `{service="payment-service", level="ERROR"}`, "start": "0", "end": "1000",
		"limit": "4", "direction": "forward",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("param %s = %q, want %q", k, got.Get(k), v)
		}
	}
	if res.Query != want["query"] {
		t.Errorf("Result.Query = %q", res.Query)
	}
}

func TestQueryRangeRetries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		failures     func(n int) (int, time.Duration)
		timeout      time.Duration
		wantErr      bool
		wantRequests int32
		wantStatus   int // for errors: expected *APIError status, 0 if none
	}{
		{
			name:         "503 twice then success",
			failures:     func(n int) (int, time.Duration) { return map[int]int{0: 503, 1: 503}[n], 0 },
			wantRequests: 3,
		},
		{
			name:         "429 is retried",
			failures:     func(n int) (int, time.Duration) { return map[int]int{0: 429}[n], 0 },
			wantRequests: 2,
		},
		{
			name:         "400 is not retried",
			failures:     func(int) (int, time.Duration) { return 400, 0 },
			wantErr:      true,
			wantRequests: 1,
			wantStatus:   400,
		},
		{
			name:         "gives up after max retries",
			failures:     func(int) (int, time.Duration) { return 503, 0 },
			wantErr:      true,
			wantRequests: 4, // 1 attempt + 3 retries
			wantStatus:   503,
		},
		{
			name: "slow attempt times out and is retried",
			failures: func(n int) (int, time.Duration) {
				if n == 0 {
					return 0, 500 * time.Millisecond
				}
				return 0, 0
			},
			timeout:      50 * time.Millisecond,
			wantRequests: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeLoki{failures: tt.failures}
			f.add(1, payment, "ok")
			c := newTestClient(serve(t, f), func(c *Config) {
				if tt.timeout > 0 {
					c.Timeout = tt.timeout
				}
			})

			res, err := c.QueryRange(context.Background(), testQuery)
			if got := f.requests.Load(); got != tt.wantRequests {
				t.Errorf("requests = %d, want %d", got, tt.wantRequests)
			}
			if !tt.wantErr {
				if err != nil || len(res.Entries) != 1 {
					t.Fatalf("err = %v, entries = %d; want success with 1 line", err, len(res.Entries))
				}
				return
			}
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != tt.wantStatus {
				t.Fatalf("err = %v, want *APIError with status %d", err, tt.wantStatus)
			}
		})
	}
}

func TestQueryRangeStopsWhenContextEnds(t *testing.T) {
	t.Parallel()
	f := &fakeLoki{failures: func(int) (int, time.Duration) { return 503, 0 }}
	c := newTestClient(serve(t, f), func(c *Config) { c.MaxRetries = 100 })
	c.backoffBase, c.backoffMax = time.Second, time.Second // long waits between retries

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.QueryRange(ctx, testQuery)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("took %v; a cancelled context must interrupt the backoff wait", elapsed)
	}
}

func TestQueryRangeReturnsPartialResultsOnError(t *testing.T) {
	t.Parallel()
	// Six lines overflow one page of 4, so the window [0,1000) is split.
	// Request 0: whole window (full, discarded). Request 1: [0,500), three
	// lines, succeeds. Request 2: [500,1000) fails permanently.
	f := &fakeLoki{failures: func(n int) (int, time.Duration) {
		if n < 2 {
			return 0, 0
		}
		return 400, 0
	}}
	for _, ts := range []int64{1, 2, 3, 600, 601, 602} {
		f.add(ts, payment, fmt.Sprintf("l%d", ts))
	}

	res, err := newTestClient(serve(t, f), nil).QueryRange(context.Background(), testQuery)
	if err == nil {
		t.Fatal("want error from the second half")
	}
	if got := lines(res); !slices.Equal(got, []string{"l1", "l2", "l3"}) {
		t.Errorf("partial result = %v, want the first half [l1 l2 l3]", got)
	}
}

func TestQueryRangeRejectsMalformedResponses(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"not json":      `<html>proxy error</html>`,
		"error status":  `{"status":"error","data":{}}`,
		"matrix result": `{"status":"success","data":{"resultType":"matrix","result":[]}}`,
		"bad timestamp": `{"status":"success","data":{"resultType":"streams","result":[{"stream":{},"values":[["abc","x"]]}]}}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				n.Add(1)
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(srv.Close)

			if _, err := newTestClient(srv, nil).QueryRange(context.Background(), testQuery); err == nil {
				t.Error("want error")
			}
			if n.Load() != 1 {
				t.Errorf("requests = %d, want 1 (a malformed response is not retried)", n.Load())
			}
		})
	}
}

func TestQueryRangeValidatesQuery(t *testing.T) {
	t.Parallel()
	f := &fakeLoki{}
	c := newTestClient(serve(t, f), nil)
	bad := testQuery
	bad.Service = ""
	if _, err := c.QueryRange(context.Background(), bad); err == nil {
		t.Error("want error for missing service")
	}
	if f.requests.Load() != 0 {
		t.Error("invalid query must not reach Loki")
	}
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	c := New(Config{}, nil) // production bounds: 200ms base, 5s cap

	for attempt, ceiling := range map[int]time.Duration{
		1: 200 * time.Millisecond, 2: 400 * time.Millisecond, 3: 800 * time.Millisecond,
		10: 5 * time.Second, 70: 5 * time.Second, // capped; 70 would overflow the shift
	} {
		for range 200 {
			if d := c.backoff(attempt, nil); d < 0 || d >= ceiling {
				t.Fatalf("backoff(%d) = %v, want [0, %v)", attempt, d, ceiling)
			}
		}
	}

	// Retry-After is honoured when longer than the jittered wait, but capped.
	if d := c.backoff(1, &APIError{Status: 429, RetryAfter: 3 * time.Second}); d != 3*time.Second {
		t.Errorf("with Retry-After 3s: %v, want 3s", d)
	}
	if d := c.backoff(1, &APIError{Status: 429, RetryAfter: time.Minute}); d != 5*time.Second {
		t.Errorf("with Retry-After 1m: %v, want 5s cap", d)
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	future := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
	tests := []struct {
		in       string
		min, max time.Duration
	}{
		{"", 0, 0},
		{"2", 2 * time.Second, 2 * time.Second},
		{"-1", 0, 0},
		{"soon", 0, 0},
		{future, 8 * time.Second, 10 * time.Second},
	}
	for _, tt := range tests {
		if got := parseRetryAfter(tt.in); got < tt.min || got > tt.max {
			t.Errorf("parseRetryAfter(%q) = %v, want [%v, %v]", tt.in, got, tt.min, tt.max)
		}
	}
}

func TestQueryRangePerQueryLineBudget(t *testing.T) {
	t.Parallel()
	f := &fakeLoki{}
	for i := range 10 {
		f.add(int64(i+1), payment, fmt.Sprintf("l%d", i))
	}
	c := newTestClient(serve(t, f), nil) // client budget: 100

	q := testQuery
	q.MaxLines = 3
	res, err := c.QueryRange(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 3 || !res.Truncated {
		t.Errorf("lines=%d truncated=%v, want 3 and true (query budget overrides client's)", len(res.Entries), res.Truncated)
	}
	if strings.Contains(res.Query, "3") {
		t.Errorf("MaxLines must not leak into LogQL: %s", res.Query)
	}
}
