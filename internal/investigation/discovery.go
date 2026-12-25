// Package investigation holds the investigation pipeline: request-ID
// discovery, concurrent log retrieval, correlation, and the processor that
// ties them to the worker pool.
package investigation

import (
	"cmp"
	"encoding/json"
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
)

// Candidate is one request ID seen in error lines, with the evidence used
// to rank it.
type Candidate struct {
	RequestID         string    `json:"requestId"`
	Services          []string  `json:"services"` // that logged an error for it, sorted
	ErrorCount        int       `json:"errorCount"`
	FirstErrorAt      time.Time `json:"firstErrorAt"`
	FirstErrorService string    `json:"firstErrorService"`
	FirstErrorMsg     string    `json:"firstErrorMsg"`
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
}

// Discover ranks the request IDs found in error lines. errorsByService maps
// a service name to the result of its error-level query.
//
// It is a pure function: no I/O, no clock. Fetching the error lines is the
// caller's job (the same concurrent per-service fetch as the main
// retrieval), which keeps this logic trivially testable.
//
// Ranking, with a deterministic tie-break:
//  1. more services with errors first: a failure crossing services is the
//     cascading kind we investigate; single-service noise sinks
//  2. more error lines
//  3. earliest first error
//  4. request ID, alphabetically
//
// Known weakness: when every candidate has one error in one service, only
// "earliest first" separates them. See docs/design.md.
func Discover(errorsByService map[string]loki.Result, topN int) Discovery {
	if topN <= 0 {
		topN = DefaultTopN
	}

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
				continue
			}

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
		candidates = append(candidates, *c)
	}
	slices.SortFunc(candidates, func(a, b Candidate) int {
		return cmp.Or(
			cmp.Compare(len(b.Services), len(a.Services)), // more services first
			cmp.Compare(b.ErrorCount, a.ErrorCount),       // more errors first
			a.FirstErrorAt.Compare(b.FirstErrorAt),        // earlier first
			strings.Compare(a.RequestID, b.RequestID),     // stable tie-break
		)
	})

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
