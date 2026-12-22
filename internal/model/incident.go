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
	ID             uuid.UUID
	Title          string
	Description    string
	Services       []string
	RequestID      *string
	WindowStart    time.Time
	WindowEnd      time.Time
	Status         Status
	AttemptCount   int
	RetryCount     int
	NextRunAt      time.Time
	LeaseToken     *uuid.UUID
	LeaseOwner     *string
	LeaseExpiresAt *time.Time
	LastError      *string
	CreatedAt      time.Time
	UpdatedAt      time.Time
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
