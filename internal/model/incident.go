package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type Status string

const (
	StatusPending    Status = "PENDING"
	StatusInProgress Status = "IN_PROGRESS"
	StatusCompleted  Status = "COMPLETED"
	StatusFailed     Status = "FAILED"
)

// Source says what created an incident.
type Source string

const (
	SourceAPI          Source = "api"
	SourceGrafanaAlert Source = "grafana_alert"
)

// CanTransitionTo reports whether a transition from s to next is valid.
func (s Status) CanTransitionTo(next Status) bool {
	switch s {
	case StatusPending:
		return next == StatusInProgress
	case StatusInProgress:
		return next == StatusCompleted || next == StatusFailed || next == StatusPending
	case StatusFailed:
		return next == StatusPending // retry
	}
	return false // StatusCompleted is terminal
}

type Incident struct {
	ID             uuid.UUID  `json:"id"`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	Services       []string   `json:"services"`
	RequestID      *string    `json:"requestId,omitempty"`
	WindowStart    time.Time  `json:"startTime"`
	WindowEnd      time.Time  `json:"endTime"`
	Status         Status     `json:"status"`
	AttemptCount   int        `json:"attemptCount"`
	RetryCount     int        `json:"retryCount"`
	NextRunAt      time.Time  `json:"nextRunAt"`
	LeaseToken     *uuid.UUID `json:"-"`
	LeaseOwner     *string    `json:"-"`
	LeaseExpiresAt *time.Time `json:"-"`
	LastError      *string    `json:"lastError,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`

	// Source is api or grafana_alert. For alerts, the group key and the
	// earliest firing startsAt record the alert episode (see repository
	// CreateFromAlert for when a notification continues one), and the raw
	// notification is kept for audit (not returned by the API).
	Source         Source          `json:"source"`
	AlertGroupKey  *string         `json:"alertGroupKey,omitempty"`
	AlertStartedAt *time.Time      `json:"alertStartedAt,omitempty"`
	AlertPayload   json.RawMessage `json:"-"`
	CreatedBy      *string         `json:"createdBy,omitempty"` // API client ID
}

type Verdict string

const (
	VerdictRootCauseIdentified  Verdict = "ROOT_CAUSE_IDENTIFIED"
	VerdictInsufficientEvidence Verdict = "INSUFFICIENT_EVIDENCE"
	VerdictNoFailureDetected    Verdict = "NO_FAILURE_DETECTED"
)

type InvestigationReport struct {
	ID               uuid.UUID
	IncidentID       uuid.UUID
	RunNumber        int
	Verdict          Verdict
	Summary          string
	AffectedServices []string
	Report           json.RawMessage
	LogCoverage      json.RawMessage
	DurationMS       int
	LLMProvider      string
	LLMModel         string
	PromptTokens     *int
	CompletionTokens *int
	CreatedAt        time.Time
}
