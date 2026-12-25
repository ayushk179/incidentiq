package investigation

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
)

var demoGraph = CallGraph{"order-service": {"payment-service", "inventory-service"}}

func newCorrelator() *Correlator { return NewCorrelator(demoGraph, DefaultSkewTolerance) }

// entry builds a Loki entry for a line; lokiTime is when Loki got it.
func entry(lokiTime time.Time, level, line string) loki.Entry {
	return loki.Entry{Timestamp: lokiTime, Labels: map[string]string{"level": level}, Line: line}
}

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

// Real scenario B lines from the dev Loki (app time inside the JSON; the
// Loki time is a few hundred microseconds later, as captured by Docker).
var (
	bOrderRecv = entry(ts("2026-12-22T22:47:24.987Z"), "INFO",
		`{"time":"2026-12-22T22:47:24.98688Z","level":"INFO","msg":"received order","request_id":"req-B","order_id":"ord-B001"}`)
	bPayment = entry(ts("2026-12-22T22:47:24.990Z"), "INFO",
		`{"time":"2026-12-22T22:47:24.98991Z","level":"INFO","msg":"processing payment","request_id":"req-B","order_id":"ord-B001","amount":49.99}`)
	bInventoryErr = entry(ts("2026-12-22T22:47:24.9923Z"), "ERROR",
		`{"time":"2026-12-22T22:47:24.992250578Z","level":"ERROR","msg":"inventory unavailable","request_id":"req-B","order_id":"ord-B001","item":"gadget","reason":"simulated out-of-stock"}`)
	bOrderErr = entry(ts("2026-12-22T22:47:24.9926Z"), "ERROR",
		`{"time":"2026-12-22T22:47:24.99256836Z","level":"ERROR","msg":"inventory reservation failed","request_id":"req-B","order_id":"ord-B001","error":"inventory-service returned 500"}`)
	aOrderErr = entry(ts("2026-12-22T22:47:24.9284Z"), "ERROR",
		`{"time":"2026-12-22T22:47:24.92830257Z","level":"ERROR","msg":"payment failed","request_id":"req-A","order_id":"ord-A001","error":"payment-service unreachable: context deadline exceeded"}`)
	aPayment = entry(ts("2026-12-22T22:47:14.93Z"), "INFO",
		`{"time":"2026-12-22T22:47:14.9291Z","level":"INFO","msg":"processing payment","request_id":"req-A","order_id":"ord-A001","amount":99.99}`)
	noiseErr = entry(ts("2026-12-22T22:40:00Z"), "ERROR",
		`{"time":"2026-12-22T22:40:00Z","level":"ERROR","msg":"decode order request","error":"EOF","request_id":"noise-1"}`)
	startupErr = entry(ts("2026-12-22T22:30:00Z"), "ERROR", `panic: listen tcp :8082: bind: address already in use`)
)

// scenarioEvidence is what Fetch would return for scenarios A and B plus
// noise: error lines (phase 1) overlap with the traces (phase 2).
func scenarioEvidence() *Evidence {
	return &Evidence{
		ErrorLines: map[string][]loki.Entry{
			"order-service":     {noiseErr, aOrderErr, bOrderErr},
			"inventory-service": {bInventoryErr},
			"payment-service":   {startupErr},
		},
		RequestIDs: []string{"req-B", "req-A"},
		Traces: []Trace{
			{Service: "order-service", RequestID: "req-B", Entries: []loki.Entry{bOrderRecv, bOrderErr}},
			{Service: "payment-service", RequestID: "req-B", Entries: []loki.Entry{bPayment}},
			{Service: "inventory-service", RequestID: "req-B", Entries: []loki.Entry{bInventoryErr}},
			{Service: "order-service", RequestID: "req-A", Entries: []loki.Entry{aOrderErr}},
			{Service: "payment-service", RequestID: "req-A", Entries: []loki.Entry{aPayment}},
			{Service: "inventory-service", RequestID: "req-A"},
		},
	}
}

func msgs(events []Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Service + ": " + e.Msg
	}
	return out
}

func chainServices(chain []FirstError) []string {
	out := make([]string, len(chain))
	for i, fe := range chain {
		out[i] = fe.Service
	}
	return out
}

func TestCorrelateScenarios(t *testing.T) {
	t.Parallel()
	c := newCorrelator().Correlate(scenarioEvidence())

	// 5 error lines (3 order, 1 inventory, 1 payment) + 6 trace lines;
	// bOrderErr, bInventoryErr and aOrderErr arrive twice.
	if c.Stats != (Stats{LinesIn: 11, Duplicates: 3, Unparsed: 1, Events: 8}) {
		t.Errorf("stats = %+v", c.Stats)
	}

	if len(c.Requests) != 2 || c.Requests[0].RequestID != "req-B" || c.Requests[1].RequestID != "req-A" {
		t.Fatalf("requests not in rank order: %+v", c.Requests)
	}
	b := c.Requests[0]
	wantB := []string{
		"order-service: received order",
		"payment-service: processing payment",
		"inventory-service: inventory unavailable",
		"order-service: inventory reservation failed",
	}
	if got := msgs(b.Events); !slices.Equal(got, wantB) {
		t.Errorf("req-B timeline:\n got %v\nwant %v", got, wantB)
	}
	if got := chainServices(b.ErrorChain); !slices.Equal(got, []string{"inventory-service", "order-service"}) {
		t.Errorf("req-B chain = %v, want inventory then order", got)
	}

	// Scenario A: the root cause (payment) logged no error, so the chain is
	// only the symptom. Step 7's mock provider handles this by noticing the
	// error text names payment-service; correlation stays factual.
	a := c.Requests[1]
	if got := chainServices(a.ErrorChain); !slices.Equal(got, []string{"order-service"}) {
		t.Errorf("req-A chain = %v, want [order-service]", got)
	}
	if got := msgs(a.Events); !slices.Equal(got, []string{"payment-service: processing payment", "order-service: payment failed"}) {
		t.Errorf("req-A timeline = %v", got)
	}

	// Errors of unfollowed requests and unparseable lines are not dropped.
	if got := msgs(c.OtherErrors); !slices.Equal(got, []string{
		"payment-service: panic: listen tcp :8082: bind: address already in use",
		"order-service: decode order request",
	}) {
		t.Errorf("other errors = %v", got)
	}

	// Global first error per service: the startup panic is payment's first.
	if got := chainServices(c.FirstErrors); !slices.Equal(got, []string{"payment-service", "order-service", "inventory-service"}) {
		t.Errorf("first errors = %v", got)
	}
}

func TestNormalize(t *testing.T) {
	t.Parallel()
	lt := ts("2026-12-22T10:00:00.5Z") // when Loki received the line

	tests := []struct {
		name string
		in   loki.Entry
		want Event
	}{
		{
			name: "app time wins over Loki time; attrs sorted; numbers exact",
			in: entry(lt, "INFO",
				`{"time":"2026-12-22T10:00:00.123456789Z","level":"info","msg":"m","request_id":"r","z":1,"amount":99.99,"a":"x"}`),
			want: Event{Time: ts("2026-12-22T10:00:00.123456789Z"), Service: "svc", Level: "INFO", RequestID: "r", Msg: "m",
				Attrs: []Attr{{"a", "x", false}, {"amount", "99.99", true}, {"z", "1", true}}, Parsed: true},
		},
		{
			name: "missing time falls back to Loki time",
			in:   entry(lt, "ERROR", `{"level":"ERROR","msg":"m"}`),
			want: Event{Time: lt, Service: "svc", Level: "ERROR", Msg: "m", Parsed: true},
		},
		{
			name: "invalid time falls back to Loki time",
			in:   entry(lt, "ERROR", `{"time":"yesterday","level":"ERROR","msg":"m"}`),
			want: Event{Time: lt, Service: "svc", Level: "ERROR", Msg: "m", Parsed: true},
		},
		{
			name: "missing level comes from the label",
			in:   entry(lt, "warn", `{"msg":"m"}`),
			want: Event{Time: lt, Service: "svc", Level: "WARN", Msg: "m", Parsed: true},
		},
		{
			name: "not JSON: raw line becomes the message",
			in:   entry(lt, "ERROR", `goroutine 1 [running]:`),
			want: Event{Time: lt, Service: "svc", Level: "ERROR", Msg: "goroutine 1 [running]:"},
		},
		{
			name: "JSON that is not an object is treated as plain text",
			in:   entry(lt, "INFO", `["a","b"]`),
			want: Event{Time: lt, Service: "svc", Level: "INFO", Msg: `["a","b"]`},
		},
		{
			name: "nested values render as compact JSON",
			in:   entry(lt, "INFO", `{"msg":"m","ctx":{"k":[1,"<b>"]},"ok":true,"none":null}`),
			want: Event{Time: lt, Service: "svc", Level: "INFO", Msg: "m", Parsed: true,
				Attrs: []Attr{{"ctx", `{"k":[1,"<b>"]}`, false}, {"none", "null", true}, {"ok", "true", true}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := normalize("svc", tt.in)
			tt.want.Raw, tt.want.LokiTime = tt.in.Line, tt.in.Timestamp
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("normalize:\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestCorrelateKeepsRealRepeats(t *testing.T) {
	t.Parallel()
	retry1 := entry(ts("2026-12-22T10:00:01Z"), "ERROR", `{"time":"2026-12-22T10:00:01Z","level":"ERROR","msg":"db timeout","request_id":"r"}`)
	retry2 := entry(ts("2026-12-22T10:00:02Z"), "ERROR", `{"time":"2026-12-22T10:00:02Z","level":"ERROR","msg":"db timeout","request_id":"r"}`)
	ev := &Evidence{
		ErrorLines: map[string][]loki.Entry{"svc": {retry1, retry2}},
		RequestIDs: []string{"r"},
		Traces:     []Trace{{Service: "svc", RequestID: "r", Entries: []loki.Entry{retry1, retry2}}},
	}
	c := newCorrelator().Correlate(ev)
	if len(c.Requests[0].Events) != 2 || c.Stats.Duplicates != 2 {
		t.Errorf("events=%d duplicates=%d; want both retries kept, only the cross-fetch copies dropped",
			len(c.Requests[0].Events), c.Stats.Duplicates)
	}
	// The same line text in another service is a different event.
	ev.ErrorLines["other-svc"] = []loki.Entry{retry1}
	if c := newCorrelator().Correlate(ev); c.Stats.Events != 3 {
		t.Errorf("events = %d, want 3 (same text, different service)", c.Stats.Events)
	}
}

func TestOrderChainNearTie(t *testing.T) {
	t.Parallel()
	base := ts("2026-12-22T10:00:00Z")
	fe := func(svc string, offset time.Duration) FirstError {
		return FirstError{Service: svc, Event: Event{Service: svc, Time: base.Add(offset)}}
	}

	tests := []struct {
		name  string
		chain []FirstError
		want  []string
	}{
		{
			name:  "callee first by time: unchanged",
			chain: []FirstError{fe("inventory-service", 0), fe("order-service", time.Millisecond)},
			want:  []string{"inventory-service", "order-service"},
		},
		{
			name:  "caller 40ms earlier (clock jitter): callee moved first",
			chain: []FirstError{fe("order-service", 0), fe("inventory-service", 40*time.Millisecond)},
			want:  []string{"inventory-service", "order-service"},
		},
		{
			name:  "caller 2s earlier: real order, kept",
			chain: []FirstError{fe("order-service", 0), fe("inventory-service", 2*time.Second)},
			want:  []string{"order-service", "inventory-service"},
		},
		{
			name:  "unrelated services within tolerance: time order kept",
			chain: []FirstError{fe("payment-service", 0), fe("inventory-service", 10*time.Millisecond)},
			want:  []string{"payment-service", "inventory-service"},
		},
		{
			name: "callee can move past several near-tied entries",
			chain: []FirstError{
				fe("order-service", 0), fe("payment-service", 20*time.Millisecond), fe("inventory-service", 30*time.Millisecond),
			},
			// payment moves before its caller order; inventory then also
			// moves before order, but not before payment, because payment
			// does not call inventory.
			want: []string{"payment-service", "inventory-service", "order-service"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := chainServices(newCorrelator().orderChain(tt.chain)); !slices.Equal(got, tt.want) {
				t.Errorf("chain = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCorrelateNoRequests(t *testing.T) {
	t.Parallel()
	c := newCorrelator().Correlate(&Evidence{ErrorLines: map[string][]loki.Entry{"svc": nil}})
	if len(c.Requests) != 0 || len(c.OtherErrors) != 0 || len(c.FirstErrors) != 0 || c.Stats.Events != 0 {
		t.Errorf("empty evidence gave %+v", c)
	}
}

// Same evidence, same correlation: map iteration order must not leak out.
func TestCorrelateIsDeterministic(t *testing.T) {
	t.Parallel()
	first := newCorrelator().Correlate(scenarioEvidence())
	for range 50 {
		if got := newCorrelator().Correlate(scenarioEvidence()); !reflect.DeepEqual(got, first) {
			t.Fatal("non-deterministic correlation")
		}
	}
}
