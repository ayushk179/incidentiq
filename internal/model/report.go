package model

import "time"

// Confidence is categorical on purpose: a model's "0.83" is false precision.
type Confidence string

const (
	ConfidenceHigh   Confidence = "HIGH"
	ConfidenceMedium Confidence = "MEDIUM"
	ConfidenceLow    Confidence = "LOW"
)

// ReportDocument is the LLM output contract (docs/design.md). Providers
// produce it, it is stored as the report JSONB, and the API returns it.
type ReportDocument struct {
	Verdict          Verdict        `json:"verdict"`
	Summary          string         `json:"summary"`
	Hypotheses       []Hypothesis   `json:"hypotheses"`
	Timeline         []TimelineItem `json:"timeline"`
	AffectedServices []string       `json:"affectedServices"`
	Remediation      []string       `json:"remediation"`
	Uncertainties    []string       `json:"uncertainties"`

	// Evidence is every cited log line as the model saw it: redacted and
	// cut. IncidentIQ fills it after validation; the model never does, so
	// a reader can check each claim against real lines without Loki.
	Evidence []EvidenceLine `json:"evidence,omitempty"`
}

// EvidenceLine is one cited log line.
type EvidenceLine struct {
	ID      string    `json:"id"`
	Time    time.Time `json:"time"`
	Service string    `json:"service"`
	Level   string    `json:"level,omitempty"`
	Line    string    `json:"line"` // as rendered in the prompt
}

// Hypothesis is one candidate root cause, citing log lines by ID.
type Hypothesis struct {
	Rank               int        `json:"rank"`
	Title              string     `json:"title"`
	OriginatingService string     `json:"originatingService"`
	Confidence         Confidence `json:"confidence"`
	Reasoning          string     `json:"reasoning"`
	EvidenceIDs        []string   `json:"evidenceIds"`
}

// TimelineItem is one cited line in the narrative of the incident.
type TimelineItem struct {
	LogID       string `json:"logId"`
	Description string `json:"description"`
}

// NewReportDocument returns a document whose list fields are empty, not
// nil, so the JSON always has [] rather than null for them.
func NewReportDocument() ReportDocument {
	return ReportDocument{
		Hypotheses:       []Hypothesis{},
		Timeline:         []TimelineItem{},
		AffectedServices: []string{},
		Remediation:      []string{},
		Uncertainties:    []string{},
	}
}
