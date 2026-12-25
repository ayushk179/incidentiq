package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// APIError is a non-200 answer from the API.
//
// The worker treats it as permanent (no more attempts) when Permanent()
// says so: it looks for that method on any error in the chain, without
// importing this package.
type APIError struct {
	HTTPStatus int
	Status     string // Google's status name, e.g. RESOURCE_EXHAUSTED
	Message    string
	RetryDelay time.Duration // from google.rpc.RetryInfo, if sent
	DailyQuota bool          // a per-day quota is used up
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("gemini: HTTP %d", e.HTTPStatus)
	if e.Status != "" {
		s += " " + e.Status
	}
	if e.DailyQuota {
		s += " (daily quota exhausted; retry after it resets)"
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// Permanent: retrying the same request cannot succeed (bad request, bad
// key, unknown model) or cannot succeed today (daily quota).
func (e *APIError) Permanent() bool {
	switch e.HTTPStatus {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	case http.StatusTooManyRequests:
		return e.DailyQuota
	}
	return false
}

func (e *APIError) retryable() bool {
	switch e.HTTPStatus {
	case http.StatusTooManyRequests:
		return !e.DailyQuota
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// BlockedError means a safety or content filter stopped the request or
// the answer. The same evidence would be blocked again.
type BlockedError struct{ Reason string }

func (e *BlockedError) Error() string   { return "gemini: blocked by content filter: " + e.Reason }
func (e *BlockedError) Permanent() bool { return true }

// transportError is a failure below HTTP (connection refused, reset,
// per-request timeout): worth retrying.
type transportError struct{ err error }

func (e *transportError) Error() string { return "gemini: " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

func retryable(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *APIError
	return errors.As(err, &ae) && ae.retryable()
}

// errorBody is Google's error envelope. details holds typed messages; we
// read two: RetryInfo (how long to wait) and QuotaFailure (which quota).
type errorBody struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Details []struct {
			Type       string `json:"@type"`
			RetryDelay string `json:"retryDelay"` // e.g. "37s"
			Violations []struct {
				QuotaID string `json:"quotaId"` // e.g. "...PerDayPerProjectPerModel-FreeTier"
			} `json:"violations"`
		} `json:"details"`
	} `json:"error"`
}

func parseAPIError(status int, raw []byte) *APIError {
	e := &APIError{HTTPStatus: status}
	var b errorBody
	if json.Unmarshal(raw, &b) != nil {
		e.Message = snippet(string(raw))
		return e
	}
	e.Status = b.Error.Status
	e.Message = snippet(b.Error.Message)
	for _, d := range b.Error.Details {
		switch {
		case strings.HasSuffix(d.Type, "google.rpc.RetryInfo"):
			if v, err := time.ParseDuration(d.RetryDelay); err == nil && v > 0 {
				e.RetryDelay = v
			}
		case strings.HasSuffix(d.Type, "google.rpc.QuotaFailure"):
			for _, v := range d.Violations {
				if strings.Contains(strings.ToLower(v.QuotaID), "perday") {
					e.DailyQuota = true
				}
			}
		}
	}
	return e
}

func snippet(s string) string {
	const n = 300
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
