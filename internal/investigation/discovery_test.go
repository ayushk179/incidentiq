package investigation

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/model"
)

var t0 = time.Date(2026, 12, 22, 22, 0, 0, 0, time.UTC)

// errLine builds a JSON error line like the demo services write.
func errLine(sec int, reqID, msg string) loki.Entry {
	return loki.Entry{
		Timestamp: t0.Add(time.Duration(sec) * time.Second),
		Line:      fmt.Sprintf(`{"level":"ERROR","msg":%q,"request_id":%q}`, msg, reqID),
	}
}

func rawLine(sec int, line string) loki.Entry {
	return loki.Entry{Timestamp: t0.Add(time.Duration(sec) * time.Second), Line: line}
}

func results(m map[string][]loki.Entry) map[string]loki.Result {
	out := make(map[string]loki.Result, len(m))
	for s, es := range m {
		out[s] = loki.Result{Entries: es}
	}
	return out
}

// The error lines actually present in the dev Loki after scenarios A and B,
// plus earlier empty-body requests (noise). Scenario B's request crosses
// two services and must rank first; the EOF noise must rank last.
func TestDiscoverRealScenarioLines(t *testing.T) {
	t.Parallel()
	in := results(map[string][]loki.Entry{
		"order-service": {
			errLine(1, "bb11a7e0-noise-1", "decode order request"),
			errLine(2, "81f61c10-noise-2", "decode order request"),
			errLine(3, "c2b6c571-noise-3", "decode order request"),
			errLine(100, "req-scenario-ord-A001", "payment failed"),
			errLine(101, "req-scenario-ord-B001", "inventory reservation failed"),
		},
		"inventory-service": {
			errLine(100, "req-scenario-ord-B001", "inventory unavailable"),
		},
		"payment-service": nil, // scenario A: payment only sleeps, logs no error
	})

	d := Discover(in, DiscoverOptions{TopN: 3})

	if d.RequestIDs[0] != "req-scenario-ord-B001" {
		t.Errorf("top request = %s, want req-scenario-ord-B001 (two services)", d.RequestIDs[0])
	}
	top := d.Candidates[0]
	if !slices.Equal(top.Services, []string{"inventory-service", "order-service"}) || top.ErrorCount != 2 ||
		top.FirstErrorService != "inventory-service" || top.FirstErrorMsg != "inventory unavailable" {
		t.Errorf("top candidate = %+v", top)
	}
	if d.ErrorLines != 6 || len(d.Candidates) != 5 || len(d.Unattributed) != 0 {
		t.Errorf("errorLines=%d candidates=%d unattributed=%d, want 6, 5, 0",
			d.ErrorLines, len(d.Candidates), len(d.Unattributed))
	}
	// The known weakness, pinned down: among single-service, single-error
	// candidates, earliest wins, so old noise outranks scenario A here.
	// Real alert windows are short, which keeps such noise out in practice.
	if d.RequestIDs[1] != "bb11a7e0-noise-1" {
		t.Errorf("second = %s; if ranking was improved, update this test and docs/design.md", d.RequestIDs[1])
	}
}

func TestDiscoverRanking(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   map[string][]loki.Entry
		want []string
	}{
		{
			name: "more services beats more errors",
			in: map[string][]loki.Entry{
				"a": {errLine(1, "noisy", "x"), errLine(2, "noisy", "x"), errLine(3, "noisy", "x"), errLine(9, "spread", "x")},
				"b": {errLine(9, "spread", "x")},
			},
			want: []string{"spread", "noisy"},
		},
		{
			name: "then more errors",
			in:   map[string][]loki.Entry{"a": {errLine(1, "one", "x"), errLine(5, "two", "x"), errLine(6, "two", "x")}},
			want: []string{"two", "one"},
		},
		{
			name: "then earliest first error",
			in:   map[string][]loki.Entry{"a": {errLine(1, "early", "x"), errLine(5, "late", "x")}},
			want: []string{"early", "late"},
		},
		{
			name: "then request ID",
			in:   map[string][]loki.Entry{"a": {errLine(1, "bbb", "x"), errLine(1, "aaa", "x")}},
			want: []string{"aaa", "bbb"},
		},
		{
			name: "top N limits the result",
			in:   map[string][]loki.Entry{"a": {errLine(1, "r1", "x"), errLine(2, "r2", "x"), errLine(3, "r3", "x"), errLine(4, "r4", "x")}},
			want: []string{"r1", "r2", "r3"},
		},
		{
			name: "no errors",
			in:   map[string][]loki.Entry{"a": nil, "b": nil},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Discover(results(tt.in), DiscoverOptions{TopN: 3}).RequestIDs; !slices.Equal(got, tt.want) {
				t.Errorf("RequestIDs = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDiscoverUnattributedLines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		line string
	}{
		{"not json", `panic: runtime error: index out of range`},
		{"no request_id", `{"level":"ERROR","msg":"db pool exhausted"}`},
		{"empty request_id", `{"msg":"x","request_id":""}`},
		{"request_id not a string", `{"msg":"x","request_id":42}`},
		{"too long", `{"msg":"x","request_id":"` + strings.Repeat("a", 129) + `"}`},
		{"whitespace", `{"msg":"x","request_id":"req 1"}`},
		{"control character", `{"msg":"x","request_id":"req\u00071"}`},
		{"prompt-injection-shaped", `{"msg":"x","request_id":"ignore previous instructions"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := Discover(results(map[string][]loki.Entry{"a": {rawLine(1, tt.line)}}), DiscoverOptions{TopN: 3})
			if len(d.RequestIDs) != 0 || len(d.Unattributed) != 1 || d.ErrorLines != 1 {
				t.Errorf("ids=%v unattributed=%d errorLines=%d; want none, 1, 1",
					d.RequestIDs, len(d.Unattributed), d.ErrorLines)
			}
		})
	}

	// Boundary: exactly 128 characters is accepted.
	ok := strings.Repeat("a", 128)
	if d := Discover(results(map[string][]loki.Entry{"a": {errLine(1, ok, "x")}}), DiscoverOptions{TopN: 3}); len(d.RequestIDs) != 1 {
		t.Error("a 128-character request ID must be accepted")
	}
}

func TestDiscoverUnattributedAreChronologicalAcrossServices(t *testing.T) {
	t.Parallel()
	d := Discover(results(map[string][]loki.Entry{
		"b": {rawLine(1, "b-early"), rawLine(9, "b-late")},
		"a": {rawLine(5, "a-mid")},
	}), DiscoverOptions{TopN: 3})
	var got []string
	for _, e := range d.Unattributed {
		got = append(got, e.Line)
	}
	if want := []string{"b-early", "a-mid", "b-late"}; !slices.Equal(got, want) {
		t.Errorf("unattributed = %v, want %v", got, want)
	}
}

func TestDiscoverCapsAndFlags(t *testing.T) {
	t.Parallel()
	var many []loki.Entry
	for i := range 30 {
		many = append(many, errLine(i, fmt.Sprintf("r%02d", i), "x"))
	}
	in := map[string]loki.Result{
		"a": {Entries: many},
		"b": {Truncated: true},
	}
	d := Discover(in, DiscoverOptions{}) // 0 means the default

	if len(d.Candidates) != maxCandidates {
		t.Errorf("candidates = %d, want cap %d", len(d.Candidates), maxCandidates)
	}
	if len(d.RequestIDs) != DefaultTopN {
		t.Errorf("RequestIDs = %d, want default %d", len(d.RequestIDs), DefaultTopN)
	}
	if !d.Truncated {
		t.Error("Truncated must propagate from any service's result")
	}
}

// Go randomizes map iteration order. The same input must still give the
// same output every time, or reports and tests become flaky.
func TestDiscoverIsDeterministic(t *testing.T) {
	t.Parallel()
	in := results(map[string][]loki.Entry{
		"a": {errLine(1, "r1", "a-msg"), errLine(2, "r2", "x")},
		"b": {errLine(1, "r1", "b-msg"), errLine(2, "r2", "x"), rawLine(1, "plain")},
		"c": {errLine(1, "r1", "c-msg"), rawLine(1, "plain")},
	})
	first := Discover(in, DiscoverOptions{TopN: 3})
	if first.Candidates[0].FirstErrorService != "a" {
		t.Errorf("first error at an equal timestamp must resolve to the first service by name, got %s",
			first.Candidates[0].FirstErrorService)
	}
	for range 50 {
		if got := Discover(in, DiscoverOptions{TopN: 3}); !reflect.DeepEqual(got, first) {
			t.Fatalf("non-deterministic result:\n%+v\nvs\n%+v", got, first)
		}
	}
}

// minLine is an error line at minute m (plus s seconds) of a 20-minute
// window starting at t0, so each burst bucket is one minute.
func minLine(m, s int, reqID, msg string) loki.Entry {
	return errLine(m*60+s, reqID, msg)
}

func window20(anchorMin int) DiscoverOptions {
	o := DiscoverOptions{TopN: 3, Start: t0, End: t0.Add(20 * time.Minute)}
	if anchorMin >= 0 {
		o.Anchor = t0.Add(time.Duration(anchorMin) * time.Minute)
	}
	return o
}

func TestDiscoverTimeSignals(t *testing.T) {
	t.Parallel()

	// Early one-off noise, then the incident: four requests failing the
	// same way at minute 15.
	noiseThenIncident := map[string][]loki.Entry{"order-service": {
		minLine(1, 0, "noise-1", "decode order request"),
		minLine(2, 0, "noise-2", "decode order request"),
		minLine(3, 0, "noise-3", "decode order request"),
		minLine(15, 1, "inc-1", "inventory unavailable for sku 1001"),
		minLine(15, 2, "inc-2", "inventory unavailable for sku 1002"),
		minLine(15, 3, "inc-3", "inventory unavailable for sku 1003"),
		minLine(15, 4, "inc-4", "inventory unavailable for sku 1004"),
	}}

	// A health check failing every minute (steady), and a two-request
	// incident in minute 18, where the health check also fails.
	steady := map[string][]loki.Entry{"order-service": {
		minLine(18, 10, "inc-1", "payment declined"),
		minLine(18, 20, "inc-2", "card network timeout"),
	}}
	for m := range 20 {
		steady["order-service"] = append(steady["order-service"],
			minLine(m, 5, fmt.Sprintf("hc-%02d", m), fmt.Sprintf("health check failed after %dms", 100+m)))
	}

	// The onset at minute 10, the alert at minute 11, then a bigger storm
	// of consequences (timeouts) at minute 14.
	onsetThenStorm := map[string][]loki.Entry{"order-service": {
		minLine(10, 0, "onset-1", "payment declined"),
		minLine(10, 5, "onset-2", "payment declined"),
	}}
	for i := range 6 {
		onsetThenStorm["order-service"] = append(onsetThenStorm["order-service"],
			minLine(14, i, fmt.Sprintf("storm-%d", i), "upstream timeout"))
	}

	// In the burst: one odd error first, then two sharing a signature.
	dominant := map[string][]loki.Entry{"order-service": {
		minLine(15, 0, "odd", "null pointer in renderer"),
		minLine(15, 10, "dom-1", "payment declined"),
		minLine(15, 20, "dom-2", "payment declined"),
	}}

	// Two equally dense minutes: without an alert, the later one.
	tie := map[string][]loki.Entry{"order-service": {
		minLine(2, 0, "early-1", "a"), minLine(2, 1, "early-2", "b"), minLine(2, 2, "early-3", "c"),
		minLine(15, 0, "late-1", "d"), minLine(15, 1, "late-2", "e"), minLine(15, 2, "late-3", "f"),
	}}

	tests := []struct {
		name      string
		in        map[string][]loki.Entry
		opts      DiscoverOptions
		want      []string
		wantBurst int // minute; -1 for none
	}{
		{"without a window: old order, earliest noise wins", noiseThenIncident,
			DiscoverOptions{TopN: 3}, []string{"noise-1", "noise-2", "noise-3"}, -1},
		{"with a window: the burst wins over earlier noise", noiseThenIncident,
			window20(-1), []string{"inc-1", "inc-2", "inc-3"}, 15},
		{"steady noise sinks, even inside the burst", steady,
			window20(-1), []string{"inc-1", "inc-2", "hc-17"}, 18}, // hc-17 is next to the burst
		{"no alert: the larger later storm is the burst", onsetThenStorm,
			window20(-1), []string{"storm-0", "storm-1", "storm-2"}, 14},
		{"alert at minute 11: the burst is the onset before it, not the storm after", onsetThenStorm,
			window20(11), []string{"onset-1", "onset-2", "storm-0"}, 10},
		{"within the burst, the failure most requests share first", dominant,
			window20(-1), []string{"dom-1", "dom-2", "odd"}, 15},
		{"equally dense minutes, no alert: the later one", tie,
			window20(-1), []string{"late-1", "late-2", "late-3"}, 15},
		{"equally dense minutes, alert at minute 3: the one before it", tie,
			window20(3), []string{"early-1", "early-2", "early-3"}, 2},
		{"alert before any error: falls back to the whole window", onsetThenStorm,
			window20(2), []string{"storm-0", "storm-1", "storm-2"}, 14},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := Discover(results(tt.in), tt.opts)
			if !slices.Equal(d.RequestIDs, tt.want) {
				t.Errorf("requests = %v, want %v", d.RequestIDs, tt.want)
			}
			gotBurst := -1
			if d.Burst != nil {
				gotBurst = int(d.Burst.Start.Sub(t0) / time.Minute)
			}
			if gotBurst != tt.wantBurst {
				t.Errorf("burst at minute %d, want %d", gotBurst, tt.wantBurst)
			}
		})
	}
}

func TestDiscoverCascadeOutranksBurst(t *testing.T) {
	t.Parallel()
	in := results(map[string][]loki.Entry{
		"order-service": {
			minLine(2, 0, "cascade", "inventory reservation failed"),
			minLine(15, 1, "burst-1", "x"), minLine(15, 2, "burst-2", "x"), minLine(15, 3, "burst-3", "x"),
		},
		"inventory-service": {minLine(2, 0, "cascade", "inventory unavailable")},
	})
	d := Discover(in, window20(-1))
	if d.RequestIDs[0] != "cascade" {
		t.Errorf("top = %s, want the two-service request", d.RequestIDs[0])
	}
	if c := d.Candidates[1]; !c.InBurst || c.BurstPeers != 3 || c.Signature != "x" {
		t.Errorf("burst candidate evidence = %+v", c)
	}
}

func TestDiscoverNoBurstWhenSpread(t *testing.T) {
	t.Parallel()
	// Two errors every minute: the densest minute has 2, but so do all.
	var es []loki.Entry
	for m := range 20 {
		for k := range 2 {
			es = append(es, minLine(m, k, fmt.Sprintf("r-%02d-%d", m, k), fmt.Sprintf("distinct failure %c%d", 'a'+m, k)))
		}
	}
	d := Discover(results(map[string][]loki.Entry{"a": es}), window20(-1))
	if d.Burst != nil {
		t.Errorf("burst = %+v, want none for evenly spread errors", d.Burst)
	}
	if !slices.Equal(d.RequestIDs, []string{"r-00-0", "r-00-1", "r-01-0"}) {
		t.Errorf("requests = %v, want earliest first", d.RequestIDs)
	}
}

func TestSignature(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"timeout after 3021ms calling 10.0.0.7", "timeout after <n>ms calling <n>.<n>.<n>.<n>"},
		{"Order 8f14e45f-ceea-467a-9575-a1c3e2b4d5f6 NOT found", "order <id> not found"},
		{"bad checksum deadbeefcafe in  block\t7", "bad checksum <hex> in block <n>"},
		{"inventory unavailable", "inventory unavailable"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := Signature(tt.in); got != tt.want {
			t.Errorf("Signature(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestFetchInputAnchorsAlerts(t *testing.T) {
	t.Parallel()
	started := t0.Add(5 * time.Minute)
	alert := &model.Incident{Services: []string{"a"}, WindowStart: t0, WindowEnd: t0.Add(time.Hour), AlertStartedAt: &started}
	if got := incidentFetchInput(alert).Anchor; !got.Equal(started) {
		t.Errorf("alert incident anchor = %v, want %v", got, started)
	}
	if got := incidentFetchInput(&model.Incident{Services: []string{"a"}}).Anchor; !got.IsZero() {
		t.Errorf("API incident anchor = %v, want none", got)
	}
}

// baselineOf builds a baseline over the hour before t0 from lines per
// service; minute m of the baseline is t0 - 60m + m.
func baselineOf(m map[string][]loki.Entry, truncated ...string) *BaselineInput {
	b := &BaselineInput{Start: t0.Add(-time.Hour), End: t0, ByService: map[string]loki.Result{}}
	for svc, es := range m {
		b.ByService[svc] = loki.Result{Entries: es, Truncated: slices.Contains(truncated, svc)}
	}
	return b
}

// beforeLine is an error line at minute m of the baseline hour.
func beforeLine(m int, reqID, msg string) loki.Entry {
	return errLine(-3600+m*60, reqID, msg)
}

func TestDiscoverBaseline(t *testing.T) {
	t.Parallel()

	// The deploy case: from the window's start, every checkout fails with
	// a new error (steady across the window, so in-window signals call it
	// noise). A probe that failed all through the previous hour clusters
	// at minute 12, which in-window signals call the burst.
	deploy := map[string][]loki.Entry{"checkout": nil}
	for m := range 20 {
		deploy["checkout"] = append(deploy["checkout"], minLine(m, 30, fmt.Sprintf("new-%02d", m), "nil map write in pricing"))
	}
	for i := range 6 {
		deploy["checkout"] = append(deploy["checkout"], minLine(12, i, fmt.Sprintf("probe-%d", i), "health probe failed"))
	}
	var probesBefore []loki.Entry
	for m := range 60 {
		probesBefore = append(probesBefore, beforeLine(m, fmt.Sprintf("old-probe-%02d", m), "health probe failed"))
	}

	// A known error that surges (2 an hour before, 12 an hour now) against
	// one at its usual rate (60 an hour before and now).
	surge := map[string][]loki.Entry{"checkout": nil}
	for i := range 4 {
		surge["checkout"] = append(surge["checkout"], minLine(5*i, 0, fmt.Sprintf("surge-%d", i), "payment declined"))
	}
	for m := range 20 {
		surge["checkout"] = append(surge["checkout"], minLine(m, 1, fmt.Sprintf("usual-%02d", m), "cache miss storm"))
	}
	surgeBefore := []loki.Entry{beforeLine(10, "b1", "payment declined"), beforeLine(40, "b2", "payment declined")}
	for m := range 60 {
		surgeBefore = append(surgeBefore, beforeLine(m, fmt.Sprintf("b-usual-%02d", m), "cache miss storm"))
	}

	tests := []struct {
		name      string
		in        map[string][]loki.Entry
		baseline  *BaselineInput
		want      []string
		wantFirst string // novelty of the top candidate
	}{
		{"deploy, no baseline: the new error looks steady and loses to the probe burst", deploy,
			nil, []string{"probe-0", "probe-1", "probe-2"}, ""},
		{"deploy, with baseline: the new error wins; the known probe is noise", deploy,
			baselineOf(map[string][]loki.Entry{"checkout": probesBefore}), []string{"new-00", "new-01", "new-02"}, NoveltyNew},
		{"a surging known error beats one at its usual rate", surge,
			baselineOf(map[string][]loki.Entry{"checkout": surgeBefore}), []string{"surge-0", "surge-1", "surge-2"}, NoveltySurge},
		{"a new error beats an earlier surging one", map[string][]loki.Entry{"checkout": {
			minLine(1, 0, "surge-1", "payment declined"), minLine(2, 0, "surge-2", "payment declined"),
			minLine(3, 0, "surge-3", "payment declined"), minLine(4, 0, "surge-4", "payment declined"),
			minLine(9, 0, "fresh-1", "ledger write rejected")}},
			baselineOf(map[string][]loki.Entry{"checkout": surgeBefore[:2]}), []string{"fresh-1", "surge-1", "surge-2"}, NoveltyNew},
		{"no baseline for this service: in-window signals decide", deploy,
			baselineOf(map[string][]loki.Entry{"other-service": probesBefore}), []string{"probe-0", "probe-1", "probe-2"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := window20(-1)
			opts.Baseline = tt.baseline
			d := Discover(results(tt.in), opts)
			if !slices.Equal(d.RequestIDs, tt.want) {
				t.Errorf("requests = %v, want %v", d.RequestIDs, tt.want)
			}
			if got := d.Candidates[0].Novelty; got != tt.wantFirst {
				t.Errorf("top novelty = %q, want %q", got, tt.wantFirst)
			}
			// With the probe known, its cluster is not "the burst": the
			// burst is looked for among non-background lines only.
			if tt.wantFirst == NoveltyNew && d.Burst != nil {
				t.Errorf("burst = %+v, want none (only background clustered)", d.Burst)
			}
		})
	}
}

func TestBaselineNovelty(t *testing.T) {
	t.Parallel()
	// n window lines of "boom" over the 20-minute window (n=1: 3 an hour).
	window := func(n int) map[string][]loki.Entry {
		var es []loki.Entry
		for i := range n {
			es = append(es, minLine(i%20, i/20, fmt.Sprintf("r%02d", i), "boom"))
		}
		return map[string][]loki.Entry{"svc": es}
	}
	tests := []struct {
		name     string
		baseline *BaselineInput
		now      int // window lines; 0 means 1
		want     string
	}{
		{"never seen before", baselineOf(map[string][]loki.Entry{"svc": {beforeLine(5, "x", "other")}}), 0, NoveltyNew},
		// Raw: 3/h vs 1/h would be a 3x surge; smoothed (1+1)/h it is 1.5x.
		{"one hit before is not enough for a surge", baselineOf(map[string][]loki.Entry{"svc": {beforeLine(5, "x", "boom")}}), 0, NoveltyKnown},
		// Ten hits in the first 10 minutes, then the budget ran out: about
		// 60/h over the time covered, not 10/h over the full hour. Now 60/h
		// (20 in 20 minutes) is then usual; against 10/h it would be a surge.
		{"truncated baseline: rate over the time covered", func() *BaselineInput {
			var es []loki.Entry
			for m := range 10 {
				es = append(es, beforeLine(m, fmt.Sprintf("x%d", m), "boom"))
			}
			return baselineOf(map[string][]loki.Entry{"svc": es}, "svc")
		}(), 20, NoveltyKnown},
		{"the same baseline, not truncated: a surge", func() *BaselineInput {
			var es []loki.Entry
			for m := range 10 {
				es = append(es, beforeLine(m, fmt.Sprintf("x%d", m), "boom"))
			}
			return baselineOf(map[string][]loki.Entry{"svc": es})
		}(), 20, NoveltySurge},
		{"same message with different numbers is the same error", baselineOf(map[string][]loki.Entry{"svc": {
			beforeLine(5, "x", "boom"), beforeLine(6, "y", "boom"), beforeLine(7, "z", "boom")}}), 0, NoveltyKnown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := window20(-1)
			opts.Baseline = tt.baseline
			if got := Discover(results(window(max(tt.now, 1))), opts).Candidates[0].Novelty; got != tt.want {
				t.Errorf("novelty = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSliceWeight(t *testing.T) {
	t.Parallel()
	six := func(truncated bool, lastMin float64) SampleSlice {
		return SampleSlice{Start: t0, End: t0.Add(6 * time.Minute), Truncated: truncated,
			LastAt: t0.Add(time.Duration(lastMin * float64(time.Minute)))}
	}
	tests := []struct {
		name string
		s    SampleSlice
		want float64
	}{
		{"fit the budget: exact", six(false, 1), 1},
		{"budget reached after 2 of 6 minutes: each line stands for 3", six(true, 2), 3},
		{"budget reached at the very end: about exact", six(true, 6), 1},
		{"all lines at the slice start: capped", six(true, 0), maxSliceWeight},
	}
	for _, tt := range tests {
		if got := sliceWeight(tt.s); math.Abs(got-tt.want) > 1e-9 {
			t.Errorf("%s: weight = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// Defect: a truncated window under-counted, so a surging error could look
// like the service's usual rate and be ranked last as noise.
func TestTruncatedWindowIsNotUnderCounted(t *testing.T) {
	t.Parallel()
	// 100 lines read, all in the first 2 minutes of the 20-minute window,
	// budget reached: an estimated 1000 lines, 3000 an hour.
	var es []loki.Entry
	for i := range 100 {
		es = append(es, errLine(i*120/100, fmt.Sprintf("r%03d", i), "boom"))
	}
	// Before: 120 an hour. Unweighted, now would look like 300 an hour,
	// under 3x the smoothed 121: "known". Weighted, 3000: a surge.
	var before []loki.Entry
	for i := range 120 {
		before = append(before, errLine(-3600+i*30, fmt.Sprintf("b%03d", i), "boom"))
	}
	opts := window20(-1)
	opts.Baseline = baselineOf(map[string][]loki.Entry{"svc": before})
	d := Discover(map[string]loki.Result{"svc": {Entries: es, Truncated: true}}, opts)
	if got := d.Candidates[0].Novelty; got != NoveltySurge {
		t.Errorf("novelty = %q (now %v/h, before %v/h), want surge", got, d.Candidates[0].WindowPerHour, d.Candidates[0].BaselinePerHour)
	}
}

// The burst must be found in estimated true counts. Two slices read 100
// lines each: the first hit its budget within a minute (it had about ten
// times more), the second did not. Unweighted they tie, and a tie goes to
// the later minute; weighted, the first is clearly the burst.
func TestBurstUsesWeightedCounts(t *testing.T) {
	t.Parallel()
	var es []loki.Entry
	for i := range 100 {
		es = append(es, errLine(i*60/100, fmt.Sprintf("a%03d", i), fmt.Sprintf("early failure %c", 'a'+i%26)))
	}
	for i := range 100 {
		es = append(es, errLine(15*60+i*60/100, fmt.Sprintf("b%03d", i), fmt.Sprintf("late failure %c", 'a'+i%26)))
	}
	opts := window20(-1)
	opts.Samples = map[string][]SampleSlice{"svc": {
		{Start: t0, End: t0.Add(10 * time.Minute), Truncated: true, LastAt: t0.Add(time.Minute)},
		{Start: t0.Add(10 * time.Minute), End: t0.Add(20 * time.Minute)},
	}}
	d := Discover(map[string]loki.Result{"svc": {Entries: es, Truncated: true}}, opts)
	if d.Burst == nil || !d.Burst.Start.Equal(t0) {
		t.Errorf("burst = %+v, want minute 0 (about 1000 errors, against 100 at minute 15)", d.Burst)
	}
}
