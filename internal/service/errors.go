package service

import (
	"fmt"
	"strings"

	"github.com/ayushk179/incidentiq/internal/model"
)

// ValidationError is returned when input fails business validation.
// It collects all failures in one pass so the caller sees everything at once.
type ValidationError struct {
	Details []ValidationDetail
}

// ValidationDetail names the field and describes the problem.
type ValidationDetail struct {
	Field string
	Issue string
}

func (e *ValidationError) Error() string {
	msgs := make([]string, len(e.Details))
	for i, d := range e.Details {
		msgs[i] = fmt.Sprintf("%s: %s", d.Field, d.Issue)
	}
	return "validation failed: " + strings.Join(msgs, "; ")
}

func (e *ValidationError) add(field, issue string) {
	e.Details = append(e.Details, ValidationDetail{Field: field, Issue: issue})
}

func (e *ValidationError) hasErrors() bool {
	return len(e.Details) > 0
}

// ReportNotReadyError means the incident exists but has no completed
// report yet. It carries the current status so the API can say why.
type ReportNotReadyError struct {
	Status model.Status
}

func (e *ReportNotReadyError) Error() string {
	return fmt.Sprintf("report not ready: incident is %s", e.Status)
}
