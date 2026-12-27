package eval

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ayushk179/incidentiq/internal/investigation"
	"github.com/ayushk179/incidentiq/internal/model"
)

// Result is one case's outcome. Its JSON form is what gets saved.
type Result struct {
	CaseID   string `json:"case"`
	Source   string `json:"source"`
	Expected Expect `json:"expected"`

	Pass   bool   `json:"pass"`
	Checks Checks `json:"checks"`
	Error  string `json:"error,omitempty"`

	Verdict      string   `json:"verdict,omitempty"`
	Origins      []string `json:"origins,omitempty"`      // hypotheses in rank order
	Confidences  []string `json:"confidences,omitempty"`  // same order
	Attempts     int      `json:"attempts"`               // provider calls (2 = repaired)
	HTTPRequests int64    `json:"httpRequests,omitempty"` // incl. retries (len(Calls))
	WaitedMS     int64    `json:"waitedMs,omitempty"`     // rate limiter + retry backoff
	// Calls: every request the provider made, retries included, with why
	// each one ended (also for calls whose analysis failed).
	Calls            []investigation.ProviderCall `json:"calls,omitempty"`
	PromptTokens     *int                         `json:"promptTokens,omitempty"`
	CompletionTokens *int                         `json:"completionTokens,omitempty"`
	DurationMS       int64                        `json:"durationMs"`

	Report json.RawMessage `json:"report,omitempty"` // the full report, for reading later

	// Exchanges are the exact texts sent to the provider and its raw
	// answers, one per call. Kept out of the JSON (cmd/eval writes them as
	// readable files) because prompts are long.
	Exchanges []Exchange `json:"-"`
}

// Exchange is one provider call as the model saw it.
type Exchange struct {
	System   string // system prompt
	User     string // user prompt (context: incident, dependencies, coverage, evidence)
	Previous string // on a repair: the rejected answer, sent back as the model's turn
	Repair   string // on a repair: the problems, as RepairPrompt renders them
	Output   string // the provider's raw answer
	Error    string // the provider's error, if the call failed
}

// Checks are the scored criteria. A case passes when all four hold.
type Checks struct {
	Valid    bool `json:"valid"`    // a report passed validation (first try or after repair)
	Verdict  bool `json:"verdict"`  // the expected verdict
	Origin   bool `json:"origin"`   // the top hypotheses name the expected services
	Evidence bool `json:"evidence"` // every key line is cited by some hypothesis
	// Confidence: the top hypothesis claims the expected confidence; nil
	// when the case does not set one. Not part of Pass.
	Confidence *bool `json:"confidence,omitempty"`
}

// Options configures a run.
type Options struct {
	Graph       investigation.CallGraph
	Context     investigation.ContextConfig
	Logger      *slog.Logger
	CaseTimeout time.Duration // per case, like the worker's job timeout; default 5m
}

// Run evaluates every case in order (one at a time: a quota-limited
// provider should not be hit in parallel by the harness).
func Run(ctx context.Context, p investigation.Provider, cases []Case, opts Options) []Result {
	results := make([]Result, 0, len(cases))
	for _, c := range cases {
		results = append(results, runCase(ctx, p, c, opts))
	}
	return results
}

func runCase(ctx context.Context, p investigation.Provider, c Case, opts Options) Result {
	res := Result{CaseID: c.ID, Source: c.Source, Expected: c.Expect}
	logs, err := NewFakeLoki(c)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	rec := &recorder{Provider: p}
	proc := investigation.NewProcessor(
		// The hour before each case's window: as in production, errors
		// already present then are background, new ones are what changed.
		investigation.NewFetcher(logs, investigation.FetchConfig{BaselineWindow: time.Hour}),
		investigation.NewCorrelator(opts.Graph, investigation.DefaultSkewTolerance),
		investigation.NewContextBuilder(opts.Context, opts.Graph),
		rec, opts.Logger,
	)
	inc := &model.Incident{
		Title: c.Title, Description: c.Description, Services: c.Services,
		WindowStart: Base.Add(-time.Minute), WindowEnd: Base.Add(5 * time.Minute),
	}

	ctx, cancel := context.WithTimeout(ctx, cmp.Or(opts.CaseTimeout, 5*time.Minute))
	defer cancel()

	start := time.Now()
	rep, err := proc.Process(ctx, inc)
	res.DurationMS = time.Since(start).Milliseconds()
	res.Attempts, res.PromptTokens, res.CompletionTokens = rec.stats()
	res.Exchanges = rec.exchanges()
	res.Calls = rec.providerCalls()
	res.HTTPRequests = int64(len(res.Calls))
	for _, c := range res.Calls {
		res.WaitedMS += c.WaitMS
	}
	if err != nil {
		res.Error = err.Error()
		return res
	}

	var doc model.ReportDocument
	if err := json.Unmarshal(rep.Report, &doc); err != nil {
		res.Error = "decode stored report: " + err.Error()
		return res
	}
	res.Report = rep.Report
	res.Verdict = string(doc.Verdict)
	for _, h := range doc.Hypotheses {
		res.Origins = append(res.Origins, h.OriginatingService)
		res.Confidences = append(res.Confidences, string(h.Confidence))
	}
	res.Checks = score(c.Expect, doc, rec.lines())
	res.Pass = res.Checks.Valid && res.Checks.Verdict && res.Checks.Origin && res.Checks.Evidence
	return res
}

// score compares a validated report with the expectation. lines are the
// lines the provider was given, to map cited IDs back to messages.
func score(want Expect, doc model.ReportDocument, lines []investigation.Line) Checks {
	ch := Checks{Valid: true, Verdict: string(doc.Verdict) == want.Verdict}

	var top []string
	for _, h := range doc.Hypotheses[:min(len(want.Origins), len(doc.Hypotheses))] {
		top = append(top, h.OriginatingService)
	}
	slices.Sort(top)
	expected := slices.Sorted(slices.Values(want.Origins))
	ch.Origin = slices.Equal(top, expected)
	if want.Confidence != "" {
		ok := len(doc.Hypotheses) > 0 && string(doc.Hypotheses[0].Confidence) == want.Confidence
		ch.Confidence = &ok
	}

	msgByID := make(map[string]string, len(lines))
	for _, l := range lines {
		msgByID[l.ID] = l.Event.Msg
	}
	var cited []string
	for _, h := range doc.Hypotheses {
		for _, id := range h.EvidenceIDs {
			cited = append(cited, msgByID[id])
		}
	}
	ch.Evidence = true
	for _, key := range want.KeyLines {
		if !slices.ContainsFunc(cited, func(m string) bool { return strings.Contains(m, key) }) {
			ch.Evidence = false
		}
	}
	return ch
}

// recorder wraps a provider to count calls, add up tokens, and keep the
// lines it was given (to score citations).
type recorder struct {
	investigation.Provider

	mu               sync.Mutex
	calls            int
	last             []investigation.Line
	prompt, complete *int
	log              []Exchange
	callLog          []investigation.ProviderCall
}

func (r *recorder) Analyze(ctx context.Context, in investigation.AnalysisInput) (*investigation.Analysis, error) {
	ex := Exchange{System: in.Prompt.System, User: in.Prompt.User}
	if in.Repair != nil {
		ex.Previous = in.Repair.Previous
		ex.Repair = investigation.RepairPrompt(in.Repair.Problems)
	}
	r.mu.Lock()
	r.calls++
	r.last = in.Lines
	r.mu.Unlock()

	an, err := r.Provider.Analyze(ctx, in)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		ex.Error = err.Error()
		var ce *investigation.CallsError
		if errors.As(err, &ce) {
			r.callLog = append(r.callLog, ce.Calls...)
		}
	} else {
		ex.Output = an.Output
		r.prompt = add(r.prompt, an.PromptTokens)
		r.complete = add(r.complete, an.CompletionTokens)
		r.callLog = append(r.callLog, an.Calls...)
	}
	r.log = append(r.log, ex)
	return an, err
}

func (r *recorder) providerCalls() []investigation.ProviderCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.callLog)
}

func (r *recorder) exchanges() []Exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.log)
}

func (r *recorder) stats() (int, *int, *int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.prompt, r.complete
}

func (r *recorder) lines() []investigation.Line {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

func add(total, n *int) *int {
	if n == nil {
		return total
	}
	sum := *n
	if total != nil {
		sum += *total
	}
	return &sum
}
