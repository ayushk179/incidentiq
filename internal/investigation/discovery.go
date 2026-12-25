// Package investigation holds the investigation pipeline: request-ID
// discovery, concurrent log retrieval, correlation, and the processor that
// ties them to the worker pool.
package investigation

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ayushk179/incidentiq/internal/loki"
)

const (
	// DefaultTopN is how many request IDs an investigation follows when the
	// incident supplies none (design.md).
	DefaultTopN = 3

	// maxCandidates bounds how many ranked candidates are kept for the
	// report's coverage record.
	maxCandidates = 20

	// maxRequestIDLen rejects absurd values: request IDs come from client
	// headers (untrusted) and later go into Loki queries and the LLM prompt.
	maxRequestIDLen = 128

	// burstBuckets is how many equal time slices the window is cut into to
	// find where errors concentrate.
	burstBuckets = 20

	// steadyShare: a signature present in at least this share of the
	// buckets is background noise, not an incident.
	steadyShare = 0.75

	// maxSignatureLen bounds a signature kept in the coverage record.
	maxSignatureLen = 200
)

// DiscoverOptions configures Discover. With a zero window, the time-based
// signals (burst, steady noise) are off and ranking is by counts only.
type DiscoverOptions struct {
	TopN       int
	Start, End time.Time // the investigation window
	// Anchor, when set, is when an alert fired. The burst that caused it
	// began at or before it, so the burst is searched for there; errors
	// that pile up afterwards are usually its consequences (retries,
	// timeouts). Zero for incidents created through the API.
	Anchor time.Time
}

// Burst is the time slice where error lines concentrate.
type Burst struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Lines int       `json:"lines"` // error lines in the slice
}

// Candidate is one request ID seen in error lines, with the evidence used
// to rank it.
type Candidate struct {
	RequestID         string    `json:"requestId"`
	Services          []string  `json:"services"` // that logged an error for it, sorted
	ErrorCount        int       `json:"errorCount"`
	FirstErrorAt      time.Time `json:"firstErrorAt"`
	FirstErrorService string    `json:"firstErrorService"`
	FirstErrorMsg     string    `json:"firstErrorMsg"`

	// Ranking evidence, so a choice can be explained and debugged.
	Signature  string `json:"signature"`            // FirstErrorMsg with variable parts replaced
	Steady     bool   `json:"steady,omitempty"`     // signature spread across the window: background noise
	InBurst    bool   `json:"inBurst,omitempty"`    // first error in or next to the burst
	BurstPeers int    `json:"burstPeers,omitempty"` // in-burst requests sharing the signature, itself included; 0 outside
}

// Discovery is the outcome of request-ID discovery.
type Discovery struct {
	RequestIDs []string    // top N, best first: what the investigation follows
	Candidates []Candidate // ranked, at most maxCandidates, for the coverage record
	ErrorLines int         // error lines examined, across services

	// Unattributed are error lines without a usable request ID (startup
	// failures, background jobs, malformed lines). They cannot be traced to
	// a request but are still evidence, so they are kept, oldest first.
	Unattributed []loki.Entry

	// Truncated: some service hit its error-line budget, so ranking saw
	// only that service's earliest errors.
	Truncated bool

	Burst *Burst // nil when errors are not concentrated anywhere
}

// Discover ranks the request IDs found in error lines. errorsByService maps
// a service name to the result of its error-level query.
//
// It is a pure function: no I/O, no clock. Fetching the error lines is the
// caller's job (the same concurrent per-service fetch as the main
// retrieval), which keeps this logic trivially testable.
//
// Ranking is by ordered keys, not a weighted score: deterministic, no
// tuned weights, and any order can be explained in a sentence.
//  1. not steady noise: an error signature present across most of the
//     window is background (a flaky check, a known recurring error)
//  2. more services with errors: a failure crossing services is the
//     cascading kind we investigate
//  3. burst peers: requests whose first error is in or next to the burst
//     (where errors concentrate) come first, and among them those whose
//     signature more in-burst requests share, the burst's dominant
//     failure. Peers are 0 outside the burst: frequency there is as
//     likely to be noise, so it is not counted.
//  4. more error lines
//  5. earliest first error
//  6. request ID, alphabetically
func Discover(errorsByService map[string]loki.Result, opts DiscoverOptions) Discovery {
	topN := opts.TopN
	if topN <= 0 {
		topN = DefaultTopN
	}
	type line struct {
		at        time.Time
		signature string // empty for unattributed lines
	}
	var lines []line

	var d Discovery
	byID := make(map[string]*Candidate)
	servicesByID := make(map[string]map[string]struct{})

	// Map iteration order is random in Go; visit services in sorted order
	// so that equal timestamps always resolve the same way.
	services := make([]string, 0, len(errorsByService))
	for s := range errorsByService {
		services = append(services, s)
	}
	slices.Sort(services)

	for _, svc := range services {
		res := errorsByService[svc]
		d.Truncated = d.Truncated || res.Truncated

		for _, e := range res.Entries {
			d.ErrorLines++
			id, msg, ok := parseErrorLine(e.Line)
			if !ok {
				d.Unattributed = append(d.Unattributed, e)
				lines = append(lines, line{at: e.Timestamp})
				continue
			}
			lines = append(lines, line{at: e.Timestamp, signature: Signature(msg)})

			c, seen := byID[id]
			if !seen {
				c = &Candidate{RequestID: id}
				byID[id] = c
				servicesByID[id] = make(map[string]struct{})
			}
			c.ErrorCount++
			servicesByID[id][svc] = struct{}{}
			if !seen || e.Timestamp.Before(c.FirstErrorAt) {
				c.FirstErrorAt = e.Timestamp
				c.FirstErrorService = svc
				c.FirstErrorMsg = msg
			}
		}
	}

	candidates := make([]Candidate, 0, len(byID))
	for id, c := range byID {
		for s := range servicesByID[id] {
			c.Services = append(c.Services, s)
		}
		slices.Sort(c.Services)
		c.Signature = Signature(c.FirstErrorMsg)
		candidates = append(candidates, *c)
	}

	// Time-based signals, when the window is known.
	if b := newBuckets(opts.Start, opts.End); b != nil {
		counts := make([]int, burstBuckets)
		sigBuckets := make(map[string]map[int]struct{})
		for _, l := range lines {
			i := b.index(l.at)
			counts[i]++
			if l.signature != "" {
				if sigBuckets[l.signature] == nil {
					sigBuckets[l.signature] = make(map[int]struct{})
				}
				sigBuckets[l.signature][i] = struct{}{}
			}
		}
		burst := b.burst(counts, opts.Anchor)
		if burst >= 0 {
			d.Burst = &Burst{Start: b.start(burst), End: b.start(burst + 1), Lines: counts[burst]}
		}
		peers := make(map[string]int)
		for i := range candidates {
			c := &candidates[i]
			c.Steady = float64(len(sigBuckets[c.Signature])) >= steadyShare*burstBuckets
			if burst >= 0 {
				// Next to the burst counts: an onset straddles slice edges.
				c.InBurst = abs(b.index(c.FirstErrorAt)-burst) <= 1
			}
			if c.InBurst {
				peers[c.Signature]++
			}
		}
		for i := range candidates {
			if candidates[i].InBurst {
				candidates[i].BurstPeers = peers[candidates[i].Signature]
			}
		}
	}

	slices.SortFunc(candidates, func(a, b Candidate) int {
		return cmp.Or(
			cmpBool(!a.Steady, !b.Steady),                 // noise last
			cmp.Compare(len(b.Services), len(a.Services)), // more services first
			cmp.Compare(b.BurstPeers, a.BurstPeers),       // in the burst, dominant failure first
			cmp.Compare(b.ErrorCount, a.ErrorCount),       // more errors first
			a.FirstErrorAt.Compare(b.FirstErrorAt),        // earlier first
			strings.Compare(a.RequestID, b.RequestID),     // stable tie-break
		)
	})
	for i := range candidates {
		candidates[i].Signature = truncateSignature(candidates[i].Signature)
	}

	d.Candidates = candidates[:min(len(candidates), maxCandidates)]
	for _, c := range candidates[:min(len(candidates), topN)] {
		d.RequestIDs = append(d.RequestIDs, c.RequestID)
	}

	slices.SortStableFunc(d.Unattributed, func(a, b loki.Entry) int {
		return a.Timestamp.Compare(b.Timestamp)
	})
	return d
}

// parseErrorLine extracts the request ID and message from a JSON log line.
// ok is false when the line is not JSON or has no usable request ID.
func parseErrorLine(line string) (requestID, msg string, ok bool) {
	// Decode only the two fields we need; encoding/json ignores the rest.
	var l struct {
		RequestID string `json:"request_id"`
		Msg       string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(line), &l); err != nil {
		return "", "", false
	}
	if !validRequestID(l.RequestID) {
		return "", "", false
	}
	return l.RequestID, l.Msg, true
}

// validRequestID accepts 1-128 characters of valid UTF-8 with no
// whitespace or control characters.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen || !utf8.ValidString(id) {
		return false
	}
	return !strings.ContainsFunc(id, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	})
}

// cmpBool orders true before false.
func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}

func abs(n int) int { return max(n, -n) }

// buckets cuts a window into burstBuckets equal slices.
type buckets struct {
	from  time.Time
	width time.Duration
}

func newBuckets(start, end time.Time) *buckets {
	if start.IsZero() || !end.After(start) {
		return nil
	}
	w := end.Sub(start) / burstBuckets
	if w <= 0 {
		return nil
	}
	return &buckets{from: start, width: w}
}

// index of the slice holding t; times outside the window go to the edge
// slices (Loki's bounds and ours may differ by a few milliseconds).
func (b *buckets) index(t time.Time) int {
	return min(max(int(t.Sub(b.from)/b.width), 0), burstBuckets-1)
}

func (b *buckets) start(i int) time.Time { return b.from.Add(time.Duration(i) * b.width) }

// burst returns the slice where errors concentrate, or -1 when they do
// not: the densest slice, if it has at least 2 lines and at least twice
// the average (evenly spread errors have no burst).
//
// With an anchor (alert time), only slices up to one after the anchor's
// are considered: the burst that fired the alert began by then. If none
// of those has errors, the whole window is used. Ties go to the slice
// nearest the anchor, or without one the latest: the incident is what
// prompted the investigation, so it is usually the recent part.
func (b *buckets) burst(counts []int, anchor time.Time) int {
	last := burstBuckets - 1
	target := last
	if !anchor.IsZero() {
		target = b.index(anchor)
		limit := min(target+1, last)
		if slices.ContainsFunc(counts[:limit+1], func(n int) bool { return n > 0 }) {
			last = limit
		}
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	best := -1
	for i := 0; i <= last; i++ {
		if best < 0 || counts[i] > counts[best] ||
			(counts[i] == counts[best] && abs(i-target) < abs(best-target)) {
			best = i
		}
	}
	if best < 0 || counts[best] < 2 || counts[best]*burstBuckets < 2*total {
		return -1
	}
	return best
}

var (
	uuidRe   = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	hexRe    = regexp.MustCompile(`\b(0x)?[0-9a-f]{8,}\b`)
	numberRe = regexp.MustCompile(`\d+`)
	spaceRe  = regexp.MustCompile(`\s+`)
)

// Signature normalises an error message so that occurrences of the same
// error compare equal: "timeout after 3021ms calling 10.0.0.7" and
// "timeout after 15ms calling 10.0.0.9" both become
// "timeout after <n>ms calling <n>.<n>.<n>.<n>".
func Signature(msg string) string {
	s := strings.ToLower(msg)
	s = uuidRe.ReplaceAllString(s, "<id>")
	s = hexRe.ReplaceAllString(s, "<hex>")
	s = numberRe.ReplaceAllString(s, "<n>")
	return strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
}

func truncateSignature(s string) string {
	if len(s) <= maxSignatureLen {
		return s
	}
	s = s[:maxSignatureLen]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
