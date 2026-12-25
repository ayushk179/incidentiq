package investigation

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
)

// DefaultSkewTolerance is how close two first errors must be for the call
// graph to override time order. It is an assumption about clock jitter
// between services, not a measured value; see docs/design.md.
const DefaultSkewTolerance = 100 * time.Millisecond

// CallGraph maps a caller to the services it calls, e.g.
// "order-service" -> ["payment-service", "inventory-service"].
type CallGraph map[string][]string

// calls reports whether caller calls callee directly.
func (g CallGraph) calls(caller, callee string) bool {
	return slices.Contains(g[caller], callee)
}

// Attr is one log field beyond the well-known ones, rendered as a string.
type Attr struct {
	Key   string
	Value string
	// Literal: the JSON value was a number, boolean or null, so the prompt
	// can show it unquoted (waited_ms=4942, not waited_ms="4942"). Safe:
	// the JSON decoder validated it, so it holds no quotes or markup.
	Literal bool
}

// Event is one normalized log line.
type Event struct {
	Time      time.Time // from the line's own "time" field; LokiTime if absent/invalid
	Service   string
	Level     string // upper case: ERROR, INFO, ...
	RequestID string
	Msg       string
	Attrs     []Attr // remaining JSON fields, sorted by key
	Raw       string // the original line, untouched
	LokiTime  time.Time
	Parsed    bool // false: not JSON; Msg is the raw line, Level from the label
}

// FirstError is the earliest error of one service.
type FirstError struct {
	Service string
	Event   Event
}

// RequestTimeline is everything one request did, across services.
type RequestTimeline struct {
	RequestID  string
	Events     []Event      // chronological, all services
	ErrorChain []FirstError // first error per service, ordered (see orderChain)
}

// Stats summarizes what correlation did, for the coverage record.
type Stats struct {
	LinesIn    int `json:"linesIn"`
	Duplicates int `json:"duplicates"`
	Unparsed   int `json:"unparsed"`
	Events     int `json:"events"`
}

// Correlation is the neutral, ordered account of the evidence. It contains
// no verdict: interpreting it is the LLM's (or the mock provider's) job.
type Correlation struct {
	Requests    []RequestTimeline // one per followed request ID, in rank order
	OtherErrors []Event           // errors of unfollowed requests, or with no request ID
	FirstErrors []FirstError      // first error per service over all events, ordered
	Stats       Stats
}

// Correlator turns fetched evidence into timelines.
type Correlator struct {
	graph CallGraph
	skew  time.Duration
}

func NewCorrelator(graph CallGraph, skewTolerance time.Duration) *Correlator {
	if skewTolerance < 0 {
		skewTolerance = 0
	}
	return &Correlator{graph: graph, skew: skewTolerance}
}

// Correlate normalizes, de-duplicates, sorts and groups the evidence. It is
// a pure function of its input: same evidence, same output, every time.
func (c *Correlator) Correlate(ev *Evidence) Correlation {
	var out Correlation
	seen := make(map[string]struct{})
	var all []Event

	add := func(service string, entries []loki.Entry) {
		for _, e := range entries {
			out.Stats.LinesIn++
			// The same captured line arrives through several fetches on
			// purpose (an error line is also part of its request's trace).
			// Only exact copies are dropped; similar lines at different
			// times are real, separate events (retries, repeats).
			key := identity(service, e.Timestamp, e.Line)
			if _, dup := seen[key]; dup {
				out.Stats.Duplicates++
				continue
			}
			seen[key] = struct{}{}
			evt := normalize(service, e)
			if !evt.Parsed {
				out.Stats.Unparsed++
			}
			all = append(all, evt)
		}
	}
	// Sorted service order so that the input map's random iteration order
	// cannot leak into the result.
	for _, svc := range slices.Sorted(maps.Keys(ev.ErrorLines)) {
		add(svc, ev.ErrorLines[svc])
	}
	for _, tr := range ev.Traces {
		add(tr.Service, tr.Entries)
	}

	slices.SortFunc(all, compareEvents)
	out.Stats.Events = len(all)

	followed := make(map[string]bool, len(ev.RequestIDs))
	for _, id := range ev.RequestIDs {
		followed[id] = true
	}
	for _, id := range ev.RequestIDs {
		tl := RequestTimeline{RequestID: id}
		for _, e := range all {
			if e.RequestID == id {
				tl.Events = append(tl.Events, e)
			}
		}
		tl.ErrorChain = c.orderChain(firstErrors(tl.Events))
		out.Requests = append(out.Requests, tl)
	}
	for _, e := range all {
		if e.Level == loki.LevelError && !followed[e.RequestID] {
			out.OtherErrors = append(out.OtherErrors, e)
		}
	}
	out.FirstErrors = c.orderChain(firstErrors(all))
	return out
}

// identity identifies one captured line: same service, same Loki
// timestamp, same text. Used for de-duplication and to look up line IDs.
func identity(service string, lokiTime time.Time, raw string) string {
	return service + "\x00" + strconv.FormatInt(lokiTime.UnixNano(), 10) + "\x00" + raw
}

// key is the event's identity.
func (e Event) key() string { return identity(e.Service, e.LokiTime, e.Raw) }

// compareEvents is a total order: event time, then service, then Loki
// time, then the raw line. Cross-service order assumes synchronized clocks.
func compareEvents(a, b Event) int {
	return cmp.Or(
		a.Time.Compare(b.Time),
		strings.Compare(a.Service, b.Service),
		a.LokiTime.Compare(b.LokiTime),
		strings.Compare(a.Raw, b.Raw),
	)
}

// firstErrors returns the earliest ERROR event of each service, in time
// order. events must already be sorted.
func firstErrors(events []Event) []FirstError {
	var out []FirstError
	done := make(map[string]bool)
	for _, e := range events {
		if e.Level == loki.LevelError && !done[e.Service] {
			done[e.Service] = true
			out = append(out, FirstError{Service: e.Service, Event: e})
		}
	}
	return out
}

// orderChain applies the near-tie rule to a time-ordered chain: when a
// callee's first error is within the skew tolerance of its caller's, the
// callee goes first. A caller logs its own failure moments after the
// callee fails, so within clock jitter the callee is the likelier cause.
//
// This is an insertion pass, not a sort comparator: "within tolerance" is
// not transitive (a~b and b~c does not imply a~c), and sort functions
// require a consistent ordering.
func (c *Correlator) orderChain(chain []FirstError) []FirstError {
	for i := 1; i < len(chain); i++ {
		for j := i; j > 0; j-- {
			caller, callee := chain[j-1], chain[j]
			if !c.graph.calls(caller.Service, callee.Service) ||
				callee.Event.Time.Sub(caller.Event.Time) > c.skew {
				break
			}
			chain[j-1], chain[j] = callee, caller
		}
	}
	return chain
}

// Well-known slog keys; everything else becomes an Attr.
const (
	keyTime      = "time"
	keyLevel     = "level"
	keyMsg       = "msg"
	keyRequestID = "request_id"
)

// normalize parses one line. Non-JSON lines still become events: a stack
// trace or a panic message is often the most important line of all.
func normalize(service string, e loki.Entry) Event {
	evt := Event{
		Time:     e.Timestamp,
		Service:  service,
		Level:    strings.ToUpper(e.Labels[keyLevel]),
		Msg:      e.Line,
		Raw:      e.Line,
		LokiTime: e.Timestamp,
	}

	// UseNumber keeps numbers as their exact text (99.99 stays "99.99"
	// instead of becoming a float64 that might print as 99.98999...).
	dec := json.NewDecoder(strings.NewReader(e.Line))
	dec.UseNumber()
	var fields map[string]any
	if err := dec.Decode(&fields); err != nil || fields == nil {
		return evt
	}
	evt.Parsed = true
	evt.Msg = ""

	if s, ok := fields[keyTime].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			evt.Time = t.UTC()
		}
	}
	if s, ok := fields[keyLevel].(string); ok && s != "" {
		evt.Level = strings.ToUpper(s)
	}
	if s, ok := fields[keyMsg].(string); ok {
		evt.Msg = s
	}
	if s, ok := fields[keyRequestID].(string); ok {
		evt.RequestID = s
	}

	// Go randomizes map iteration; sort keys so Attrs are deterministic.
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		switch k {
		case keyTime, keyLevel, keyMsg, keyRequestID:
			continue
		}
		evt.Attrs = append(evt.Attrs, Attr{Key: k, Value: renderValue(fields[k]), Literal: isLiteral(fields[k])})
	}
	return evt
}

// renderValue turns a decoded JSON value into a plain string.
// isLiteral reports JSON numbers, booleans and null.
func isLiteral(v any) bool {
	switch v.(type) {
	case json.Number, bool, nil:
		return true
	}
	return false
}

func renderValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	default: // objects and arrays: compact JSON
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(x); err != nil {
			return ""
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
}
