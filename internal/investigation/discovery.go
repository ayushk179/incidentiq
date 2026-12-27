// Package investigation holds the investigation pipeline: request-ID
// discovery, concurrent log retrieval, correlation, and the processor that
// ties them to the worker pool.
package investigation

import (
	"cmp"
	"encoding/json"
	"math"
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

	// surgeRatio: a signature already seen in the baseline counts as a
	// surge when its rate in the window is at least this many times its
	// baseline rate; below it, the error is this service's normal noise.
	surgeRatio = 3.0

	// maxSliceWeight caps how many lines one sampled line may stand for, so
	// that a few lines at the very start of a slice do not imply an
	// enormous rate.
	maxSliceWeight = 60.0
)

// Novelty of an error signature compared with the baseline.
const (
	NoveltyNew   = "new"   // not seen in the baseline at all
	NoveltySurge = "surge" // seen, but now at >= surgeRatio times the rate
	NoveltyKnown = "known" // seen at a similar rate: this service's background
)

// BaselineInput is the error lines of a reference period just before the
// window, per service. A service whose baseline fetch failed is absent:
// its candidates get no novelty and fall back to in-window signals.
type BaselineInput struct {
	Start, End time.Time
	ByService  map[string]loki.Result
	Samples    map[string][]SampleSlice // services read in slices (see Fetcher.sampleNoisy)
}

// DiscoverOptions configures Discover. With a zero window, the time-based
// signals (burst, steady noise) are off and ranking is by counts only.
type DiscoverOptions struct {
	TopN       int
	Start, End time.Time // the investigation window
	// Baseline, when set, says what was normal before the window: errors
	// that were already happening at a similar rate are background noise,
	// errors that are new or surging are what changed.
	Baseline *BaselineInput

	// Samples, per service, when its error lines were read in time slices
	// because there were too many. Absent: one read of the whole window,
	// possibly truncated (then its lines stand for more, see sliceWeight).
	Samples map[string][]SampleSlice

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
	Lines int       `json:"lines"` // error lines in the slice (estimated when sampled)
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

	// Against the baseline (empty when there is none for its service).
	Novelty         string  `json:"novelty,omitempty"`         // new | surge | known
	WindowPerHour   float64 `json:"windowPerHour,omitempty"`   // its signature's rate in the window, in its first service
	BaselinePerHour float64 `json:"baselinePerHour,omitempty"` // the same before the window (raw, unsmoothed)
}

// noise: background errors, ranked last. With a baseline for its service,
// that means "known" (as frequent before the window as in it); without
// one, the in-window guess "steady" (spread across the whole window).
func (c Candidate) noise() bool {
	if c.Novelty != "" {
		return c.Novelty == NoveltyKnown
	}
	return c.Steady
}

// noveltyRank: new first, then surging, then everything else.
func (c Candidate) noveltyRank() int {
	switch c.Novelty {
	case NoveltyNew:
		return 0
	case NoveltySurge:
		return 1
	}
	return 2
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
//  1. not noise: with a baseline, an error as frequent before the window
//     as in it is this service's background; without one, an error spread
//     across the whole window probably is (see Candidate.noise)
//  2. more services with errors: a failure crossing services is the
//     cascading kind we investigate
//  3. new, then surging, errors: what changed when the incident began
//  4. burst peers: requests whose first error is in or next to the burst
//     (where errors concentrate) come first, and among them those whose
//     signature more in-burst requests share, the burst's dominant
//     failure. Peers are 0 outside the burst: frequency there is as
//     likely to be noise, so it is not counted.
//  5. more error lines
//  6. earliest first error
//  7. request ID, alphabetically
func Discover(errorsByService map[string]loki.Result, opts DiscoverOptions) Discovery {
	topN := opts.TopN
	if topN <= 0 {
		topN = DefaultTopN
	}
	type line struct {
		at        time.Time
		service   string
		signature string  // empty for unattributed lines
		weight    float64 // how many lines this one stands for (sampling)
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
		weight := weigher(opts.Samples[svc], opts.Start, opts.End, res)

		for _, e := range res.Entries {
			d.ErrorLines++
			id, msg, ok := parseErrorLine(e.Line)
			if !ok {
				d.Unattributed = append(d.Unattributed, e)
				lines = append(lines, line{at: e.Timestamp, service: svc, weight: weight(e.Timestamp)})
				continue
			}
			lines = append(lines, line{at: e.Timestamp, service: svc, signature: Signature(msg), weight: weight(e.Timestamp)})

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

	// Novelty against the baseline, first: the burst below must be found
	// among lines that are not this service's background, or a noisy
	// probe that happens to cluster would decide where "the burst" is.
	known := make(map[sigKey]bool)
	if opts.Baseline != nil && opts.End.After(opts.Start) {
		window := opts.End.Sub(opts.Start)
		inWindow := make(map[sigKey]float64) // estimated true counts
		for _, l := range lines {
			if l.signature != "" {
				inWindow[sigKey{l.service, l.signature}] += l.weight
			}
		}
		before, covered := baselineCounts(opts.Baseline)
		cover := opts.Baseline.End.Sub(opts.Baseline.Start)
		classify := func(k sigKey) (novelty string, nowRate, beforeRate float64) {
			if !covered[k.service] {
				return "", 0, 0 // no baseline for this service
			}
			nowRate, beforeRate = perHour(inWindow[k], window), perHour(before[k], cover)
			switch {
			case before[k] == 0:
				return NoveltyNew, nowRate, beforeRate
			// Smoothed (+1): one baseline hit must not make any rate a surge.
			case nowRate >= surgeRatio*perHour(before[k]+1, cover):
				return NoveltySurge, nowRate, beforeRate
			}
			return NoveltyKnown, nowRate, beforeRate
		}
		for k := range inWindow {
			if n, _, _ := classify(k); n == NoveltyKnown {
				known[k] = true
			}
		}
		for i := range candidates {
			c := &candidates[i]
			c.Novelty, c.WindowPerHour, c.BaselinePerHour = classify(sigKey{c.FirstErrorService, c.Signature})
		}
	}

	// Time-based signals, when the window is known.
	if b := newBuckets(opts.Start, opts.End); b != nil {
		counts := make([]float64, burstBuckets) // estimated true counts
		sigBuckets := make(map[string]map[int]struct{})
		for _, l := range lines {
			i := b.index(l.at)
			if !known[sigKey{l.service, l.signature}] {
				counts[i] += l.weight // the burst is looked for among non-background lines
			}
			if l.signature != "" {
				if sigBuckets[l.signature] == nil {
					sigBuckets[l.signature] = make(map[int]struct{})
				}
				sigBuckets[l.signature][i] = struct{}{}
			}
		}
		burst := b.burst(counts, opts.Anchor)
		if burst >= 0 {
			d.Burst = &Burst{Start: b.start(burst), End: b.start(burst + 1), Lines: int(math.Round(counts[burst]))}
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
			cmpBool(!a.noise(), !b.noise()),               // background noise last
			cmp.Compare(len(b.Services), len(a.Services)), // more services first
			cmp.Compare(a.noveltyRank(), b.noveltyRank()), // new, then surging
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
func (b *buckets) burst(counts []float64, anchor time.Time) int {
	last := burstBuckets - 1
	target := last
	if !anchor.IsZero() {
		target = b.index(anchor)
		limit := min(target+1, last)
		if slices.ContainsFunc(counts[:limit+1], func(n float64) bool { return n > 0 }) {
			last = limit
		}
	}
	total := 0.0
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

type sigKey struct{ service, signature string }

// baselineCounts estimates how often each error signature occurred per
// service in the baseline, weighting sampled or truncated reads like the
// window's (sliceWeight). Request IDs do not matter here: any error line
// with a message counts. covered lists the services that have a baseline.
func baselineCounts(b *BaselineInput) (map[sigKey]float64, map[string]bool) {
	counts := make(map[sigKey]float64)
	covered := make(map[string]bool, len(b.ByService))
	if !b.End.After(b.Start) {
		return counts, covered
	}
	for svc, res := range b.ByService {
		covered[svc] = true
		weight := weigher(b.Samples[svc], b.Start, b.End, res)
		for _, e := range res.Entries {
			if msg, ok := parseMsg(e.Line); ok {
				counts[sigKey{svc, Signature(msg)}] += weight(e.Timestamp)
			}
		}
	}
	return counts, covered
}

// weigher returns, for a line's time, how many lines it stands for. A read
// that fit its budget is exact (1). A truncated one read the oldest lines
// of its slice only, up to LastAt, so each stands for slice/covered lines:
// 100 lines covering the first 2 of 6 minutes estimate 300. Without
// explicit slices, the whole period is one slice.
func weigher(samples []SampleSlice, start, end time.Time, res loki.Result) func(time.Time) float64 {
	if len(samples) == 0 {
		s := SampleSlice{Start: start, End: end, Truncated: res.Truncated}
		if n := len(res.Entries); n > 0 {
			s.LastAt = res.Entries[n-1].Timestamp
		}
		samples = []SampleSlice{s}
	}
	return func(t time.Time) float64 {
		for _, s := range samples {
			if !t.Before(s.Start) && t.Before(s.End) {
				return sliceWeight(s)
			}
		}
		return 1
	}
}

func sliceWeight(s SampleSlice) float64 {
	full := s.End.Sub(s.Start)
	if !s.Truncated || full <= 0 {
		return 1
	}
	cover := s.LastAt.Sub(s.Start)
	if cover <= 0 {
		return maxSliceWeight
	}
	return min(max(float64(full)/float64(cover), 1), maxSliceWeight)
}

func perHour(n float64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return math.Round(n/d.Hours()*10) / 10
}

// parseMsg extracts the message of a JSON log line.
func parseMsg(line string) (string, bool) {
	var l struct {
		Msg string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(line), &l); err != nil || l.Msg == "" {
		return "", false
	}
	return l.Msg, true
}
