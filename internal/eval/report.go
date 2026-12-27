package eval

import (
	"fmt"
	"github.com/ayushk179/incidentiq/internal/investigation"
	"strings"
)

// Summary aggregates a run.
type Summary struct {
	Cases            int   `json:"cases"`
	Passed           int   `json:"passed"`
	FirstTryValid    int   `json:"firstTryValid"` // valid without a repair
	Errors           int   `json:"errors"`
	Requests         int   `json:"requests"`     // provider calls
	HTTPRequests     int64 `json:"httpRequests"` // incl. retries; 0 if not counted
	PromptTokens     int   `json:"promptTokens"`
	CompletionTokens int   `json:"completionTokens"`
	TotalMS          int64 `json:"totalMs"`
	ConfidenceCases  int   `json:"confidenceCases"` // answered cases that expect a confidence
	ConfidenceOK     int   `json:"confidenceOk"`    // of those, claimed as expected
}

func Summarize(results []Result) Summary {
	var s Summary
	for _, r := range results {
		s.Cases++
		s.Requests += r.Attempts
		s.HTTPRequests += r.HTTPRequests
		s.TotalMS += r.DurationMS
		if r.Pass {
			s.Passed++
		}
		if r.Expected.Confidence != "" && r.Error == "" { // an errored case was never answered
			s.ConfidenceCases++
			if c := r.Checks.Confidence; c != nil && *c {
				s.ConfidenceOK++
			}
		}
		if r.Error != "" {
			s.Errors++
		} else if r.Attempts == 1 {
			s.FirstTryValid++
		}
		if r.PromptTokens != nil {
			s.PromptTokens += *r.PromptTokens
		}
		if r.CompletionTokens != nil {
			s.CompletionTokens += *r.CompletionTokens
		}
	}
	return s
}

// Markdown renders the results as a table plus a summary line.
func Markdown(title string, results []Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s\n\n", title)
	b.WriteString("| Case | Source | Expected | Got (rank order) | Verdict | Origin | Evidence | Confidence | Calls (HTTP) | Tokens in/out | Time (waited) | Pass |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range results {
		got := "-"
		if r.Error != "" {
			got = "error: " + shorten(r.Error, 60)
		} else if len(r.Origins) > 0 {
			parts := make([]string, len(r.Origins))
			for i := range r.Origins {
				parts[i] = r.Origins[i] + " " + r.Confidences[i]
			}
			got = strings.Join(parts, ", ")
		}
		expected := strings.Join(r.Expected.Origins, " + ")
		if expected == "" {
			expected = r.Expected.Verdict
		}
		conf := "-"
		if r.Expected.Confidence != "" {
			expected += " " + r.Expected.Confidence
		}
		if r.Expected.Confidence != "" && r.Error == "" {
			conf = "✗"
			if c := r.Checks.Confidence; c != nil && *c {
				conf = "✓"
			}
		}
		source, _, _ := strings.Cut(r.Source, ":")
		calls := fmt.Sprint(r.Attempts)
		if r.HTTPRequests > 0 {
			calls += fmt.Sprintf(" (%d)", r.HTTPRequests)
		}
		if failed := failedOutcomes(r.Calls); failed != "" {
			calls += " " + failed
		}
		took := fmt.Sprintf("%.1fs", float64(r.DurationMS)/1000)
		if r.WaitedMS > 0 {
			took += fmt.Sprintf(" (%.1fs)", float64(r.WaitedMS)/1000)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			r.CaseID, source, expected, got, mark(r.Checks.Verdict), mark(r.Checks.Origin), mark(r.Checks.Evidence),
			conf, calls, tokens(r), took, passMark(r.Pass))
	}
	s := Summarize(results)
	fmt.Fprintf(&b, "\n**%d/%d passed**, %d valid on the first try, %d errors, %d provider calls (%d HTTP requests), %d/%d tokens in/out, %.0fs total.\n",
		s.Passed, s.Cases, s.FirstTryValid, s.Errors, s.Requests, s.HTTPRequests, s.PromptTokens, s.CompletionTokens, float64(s.TotalMS)/1000)
	if s.ConfidenceCases > 0 {
		fmt.Fprintf(&b, "Confidence as expected in **%d/%d** answered cases that set one (not part of pass).\n", s.ConfidenceOK, s.ConfidenceCases)
	}
	return b.String()
}

// Transcript renders one case's provider calls as Markdown, for a human to
// review exactly what the model was given and what it answered. The
// system prompt is the same for every case, so it is written once
// elsewhere (see SystemPrompt) and only referenced here.
func Transcript(r Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Case %s: what the model saw\n\n", r.CaseID)
	fmt.Fprintf(&b, "Source: %s  \nExpected: %s %s  \nResult: %s\n\n",
		r.Source, r.Expected.Verdict, strings.Join(r.Expected.Origins, " + "), passMark(r.Pass))
	b.WriteString("The system prompt (identical for every case) is in `system-prompt.md`.\n")
	for i, ex := range r.Exchanges {
		fmt.Fprintf(&b, "\n## Call %d\n\n", i+1)
		if ex.Repair == "" {
			b.WriteString("### User prompt\n\n" + fence(ex.User, "text"))
		} else {
			b.WriteString("Same system and user prompt as call 1, followed by the rejected answer and the repair request.\n\n")
			b.WriteString("### Previous answer (sent back as the model's turn)\n\n" + fence(ex.Previous, "json"))
			b.WriteString("### Repair request\n\n" + fence(ex.Repair, "text"))
		}
		if ex.Error != "" {
			b.WriteString("### Error\n\n" + fence(ex.Error, "text"))
		} else {
			b.WriteString("### Raw answer\n\n" + fence(ex.Output, "json"))
		}
	}
	return b.String()
}

// SystemPrompt returns the system prompt of the first recorded call.
func SystemPrompt(results []Result) string {
	for _, r := range results {
		for _, ex := range r.Exchanges {
			return ex.System
		}
	}
	return ""
}

// fence wraps text in a ~~~ code block (log lines may contain backticks).
func fence(s, lang string) string {
	return "~~~" + lang + "\n" + strings.TrimRight(s, "\n") + "\n~~~\n\n"
}

// failedOutcomes lists why requests failed, e.g. "timeout×2, http_503".
func failedOutcomes(calls []investigation.ProviderCall) string {
	var order []string
	count := map[string]int{}
	for _, c := range calls {
		if c.Outcome == "ok" {
			continue
		}
		if count[c.Outcome] == 0 {
			order = append(order, c.Outcome)
		}
		count[c.Outcome]++
	}
	parts := make([]string, len(order))
	for i, o := range order {
		parts[i] = o
		if count[o] > 1 {
			parts[i] += fmt.Sprintf("×%d", count[o])
		}
	}
	return strings.Join(parts, ", ")
}

func mark(ok bool) string {
	if ok {
		return "✓"
	}
	return "✗"
}

func passMark(ok bool) string {
	if ok {
		return "**pass**"
	}
	return "FAIL"
}

func tokens(r Result) string {
	if r.PromptTokens == nil {
		return "-"
	}
	out := 0
	if r.CompletionTokens != nil {
		out = *r.CompletionTokens
	}
	return fmt.Sprintf("%d/%d", *r.PromptTokens, out)
}

func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
