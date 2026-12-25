package loki

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// Label names written by Grafana Alloy (alloy/config.alloy). Only these two
// are labels; everything else, request_id included, stays in the log line
// because high-cardinality labels explode Loki's index.
const (
	LabelService = "service"
	LabelLevel   = "level"
)

// LevelError is the value of the level label for error lines. slog writes
// levels in upper case and Alloy copies them verbatim; label matching is
// case-sensitive, so {level="error"} would match nothing.
const LevelError = "ERROR"

// Query describes the log lines to fetch for one service in one window.
// Callers describe *what* they want; LogQL is built here, never by hand,
// so that untrusted values (request IDs from alerts or API callers) are
// always escaped.
type Query struct {
	Service   string    // required: value of the service label
	Level     string    // optional: value of the level label, e.g. LevelError
	RequestID string    // optional: exact request_id inside the JSON line
	Contains  []string  // optional: substrings every line must contain
	Start     time.Time // inclusive
	End       time.Time // exclusive

	// MaxLines overrides the client's line budget for this query; 0 keeps
	// the client default. Not part of the LogQL.
	MaxLines int
}

// LogQL renders the query, for example:
//
//	{service="payment-service", level="ERROR"} |= "req-1" | json | request_id="req-1"
//
// The |= substring filter is cheap and runs first, discarding most lines
// before the more expensive | json parser; the exact request_id match then
// removes false positives such as "req-12".
func (q Query) LogQL() (string, error) {
	if q.Service == "" {
		return "", errors.New("loki: query: service is required")
	}
	if !q.End.After(q.Start) {
		return "", errors.New("loki: query: end must be after start")
	}

	var b strings.Builder
	b.WriteString("{" + LabelService + "=" + quote(q.Service))
	if q.Level != "" {
		b.WriteString(", " + LabelLevel + "=" + quote(q.Level))
	}
	b.WriteString("}")

	if q.RequestID != "" {
		b.WriteString(" |= " + quote(q.RequestID))
	}
	for _, s := range q.Contains {
		if s != "" {
			b.WriteString(" |= " + quote(s))
		}
	}
	if q.RequestID != "" {
		b.WriteString(" | json | request_id=" + quote(q.RequestID))
	}
	return b.String(), nil
}

// quote renders s as a LogQL string literal. LogQL parses double-quoted
// strings with Go's escaping rules (it uses strconv.Unquote), so
// strconv.Quote is the exact inverse: a value containing `"` or `\` cannot
// terminate the string early and inject query syntax.
func quote(s string) string {
	return strconv.Quote(s)
}
