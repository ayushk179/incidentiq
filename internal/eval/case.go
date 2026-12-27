// Package eval measures how well a provider finds root causes. It runs the
// real pipeline (fetch, discovery, correlation, context, provider,
// validation, repair) on fixed cases whose logs are served by a fake Loki,
// and scores the reports deterministically: no model judges another.
package eval

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/ayushk179/incidentiq/internal/loki"
)

//go:embed cases/*.json
var casesFS embed.FS

// Case is one incident with its logs and the expected answer.
type Case struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Source      string    `json:"source"` // "real: ..." or "synthetic: ..."
	Services    []string  `json:"services"`
	Logs        []LogLine `json:"logs"`
	Expect      Expect    `json:"expect"`
}

// LogLine is one log line, placed `us` microseconds after the case's base
// time. Line is the JSON object the service wrote; its "time" field is
// filled in from us.
type LogLine struct {
	US      int64          `json:"us"`
	Service string         `json:"service"`
	Line    map[string]any `json:"line"`
}

// Expect is what a correct report says.
type Expect struct {
	Verdict string `json:"verdict"`
	// Origins: the top len(Origins) hypotheses must name exactly these
	// services, in any order (two for a case with two failures).
	Origins []string `json:"origins"`
	// KeyLines: messages of root-cause lines that a hypothesis must cite.
	KeyLines []string `json:"keyLines"`
	// Confidence, when set, is what the top hypothesis should claim under
	// the prompt's rule (HIGH only if the originating service's own lines
	// show the failure). Scored separately from Pass: calibration.
	Confidence string `json:"confidence,omitempty"`
}

// Base is when every case's logs start.
var Base = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// LoadCases returns the embedded cases, sorted by ID.
func LoadCases() ([]Case, error) {
	paths, err := fs.Glob(casesFS, "cases/*.json")
	if err != nil {
		return nil, err
	}
	var cases []Case
	for _, p := range paths {
		raw, err := casesFS.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var c Case
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields() // a typo in a case file should fail loudly
		dec.UseNumber()
		if err := dec.Decode(&c); err != nil {
			return nil, fmt.Errorf("eval: %s: %w", p, err)
		}
		if c.ID == "" || len(c.Services) == 0 || c.Expect.Verdict == "" {
			return nil, fmt.Errorf("eval: %s: id, services and expect.verdict are required", p)
		}
		cases = append(cases, c)
	}
	slices.SortFunc(cases, func(a, b Case) int { return cmp.Compare(a.ID, b.ID) })
	return cases, nil
}

// lokiLag is how much later than the app's own timestamp Loki records a
// line (Docker capture delay), as seen on the dev stack.
const lokiLag = 250 * time.Microsecond

// FakeLoki serves a case's lines and filters them the way the real
// queries do: by service label, by level label, and by request ID.
// Exported for the API's end-to-end tests, which put it behind HTTP.
type FakeLoki struct{ entries []fakeEntry }

type fakeEntry struct {
	service, level, requestID string
	entry                     loki.Entry
}

func NewFakeLoki(c Case) (*FakeLoki, error) {
	f := &FakeLoki{}
	for i, l := range c.Logs {
		at := Base.Add(time.Duration(l.US) * time.Microsecond)
		obj := make(map[string]any, len(l.Line)+1)
		for k, v := range l.Line {
			obj[k] = v
		}
		obj["time"] = at.Format(time.RFC3339Nano)
		line, err := json.Marshal(obj)
		if err != nil {
			return nil, fmt.Errorf("eval: case %s log %d: %w", c.ID, i, err)
		}
		level, _ := l.Line["level"].(string)
		reqID, _ := l.Line["request_id"].(string)
		f.entries = append(f.entries, fakeEntry{
			service: l.Service, level: level, requestID: reqID,
			entry: loki.Entry{
				Timestamp: at.Add(lokiLag),
				Labels:    map[string]string{"service": l.Service, "level": level},
				Line:      string(line),
			},
		})
	}
	return f, nil
}

func (f *FakeLoki) QueryRange(_ context.Context, q loki.Query) (loki.Result, error) {
	var res loki.Result
	for _, e := range f.entries {
		ts := e.entry.Timestamp
		switch {
		case e.service != q.Service,
			q.Level != "" && e.level != q.Level,
			q.RequestID != "" && e.requestID != q.RequestID,
			ts.Before(q.Start) || !ts.Before(q.End):
			continue
		}
		res.Entries = append(res.Entries, e.entry)
	}
	slices.SortFunc(res.Entries, func(a, b loki.Entry) int { return a.Timestamp.Compare(b.Timestamp) })
	res.Pages = 1
	return res, nil
}
