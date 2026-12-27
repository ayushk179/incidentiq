package service

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/model"
)

// AlertInput is an alert notification, independent of the system that sent
// it: the Grafana handler fills it today; another alert source would too.
type AlertInput struct {
	Source   model.Source
	GroupKey string // the sender's id for the alert group
	Firing   bool   // false for a "resolved" notification
	Alerts   []AlertItem
	Payload  json.RawMessage // the raw notification, stored for audit
}

// AlertItem is one alert instance.
type AlertItem struct {
	Firing      bool
	Labels      map[string]string
	Annotations map[string]string
	StartsAt    time.Time
}

// AlertOutcome says what an alert notification led to.
type AlertOutcome string

const (
	AlertCreated   AlertOutcome = "created"   // a new investigation
	AlertDuplicate AlertOutcome = "duplicate" // the episode is already being investigated
	AlertSkipped   AlertOutcome = "skipped"   // nothing to investigate (see SkipReason)
)

type AlertResult struct {
	Outcome    AlertOutcome
	Incident   *model.Incident // nil when skipped
	SkipReason string          // resolved | no_firing_alerts | no_known_services
}

// CreateFromAlert turns a notification into an investigation, at most once
// per alert episode (see repository CreateFromAlert for what continues one).
func (s *Service) CreateFromAlert(ctx context.Context, in AlertInput) (*AlertResult, error) {
	inc, skip, err := s.planAlert(in, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if skip != "" {
		return &AlertResult{Outcome: AlertSkipped, SkipReason: skip}, nil
	}
	// Resolved alerts count here: one that resolved in this very
	// notification still shows the episode had begun by its start.
	since := *inc.AlertStartedAt
	for _, a := range in.Alerts {
		if !a.StartsAt.IsZero() && a.StartsAt.Before(since) {
			since = a.StartsAt
		}
	}
	created, err := s.repo.CreateFromAlert(ctx, inc, since)
	if err != nil {
		return nil, fmt.Errorf("service: create incident from alert: %w", err)
	}
	outcome := AlertCreated
	if !created {
		outcome = AlertDuplicate
	}
	return &AlertResult{Outcome: outcome, Incident: inc}, nil
}

// planAlert is the pure mapping from a notification to an incident, or a
// reason to skip it. Kept free of I/O so every rule is table-tested.
func (s *Service) planAlert(in AlertInput, now time.Time) (*model.Incident, string, error) {
	if strings.TrimSpace(in.GroupKey) == "" {
		ve := &ValidationError{}
		ve.add("groupKey", "required")
		return nil, "", ve
	}
	if !in.Firing {
		return nil, "resolved", nil
	}
	var firing []AlertItem
	for _, a := range in.Alerts {
		if a.Firing {
			firing = append(firing, a)
		}
	}
	if len(firing) == 0 {
		return nil, "no_firing_alerts", nil
	}

	// Services: those named by the alerts, then everything they call. The
	// symptom shows where users notice; the cause is often downstream.
	allowed := make(map[string]bool, len(s.cfg.AllowedServices))
	for _, a := range s.cfg.AllowedServices {
		allowed[a] = true
	}
	var alerting []string
	for _, a := range firing {
		if svc := a.Labels[s.cfg.AlertServiceLabel]; allowed[svc] && !slices.Contains(alerting, svc) {
			alerting = append(alerting, svc)
		}
	}
	if len(alerting) == 0 {
		return nil, "no_known_services", nil
	}
	slices.Sort(alerting)
	called := downstream(alerting, s.cfg.ServiceDependencies, allowed)
	services := append(slices.Clone(alerting), called...)

	// The episode starts at the earliest alert. Truncated to microseconds,
	// the database's precision, so the idempotency key compares equal.
	started := time.Time{}
	for _, a := range firing {
		if !a.StartsAt.IsZero() && (started.IsZero() || a.StartsAt.Before(started)) {
			started = a.StartsAt
		}
	}
	if started.IsZero() {
		started = now
	}
	started = started.UTC().Truncate(time.Microsecond)

	// Window: from a little before the alert (errors precede the alert by
	// the rule's evaluation delay) to now, capped to the most recent
	// MaxWindow. A start "in the future" (sender clock skew) is clamped.
	end := now
	start := started.Add(-s.cfg.AlertLookback)
	if !start.Before(end) {
		start = end.Add(-s.cfg.AlertLookback)
	}
	if end.Sub(start) > s.cfg.MaxWindow {
		start = end.Add(-s.cfg.MaxWindow)
	}

	groupKey := in.GroupKey
	return &model.Incident{
		ID:             uuid.New(),
		Title:          truncate(alertTitle(firing), maxTitleLen),
		Description:    truncate(alertDescription(firing, alerting, called), maxDescriptionLen),
		Services:       services,
		WindowStart:    start,
		WindowEnd:      end,
		Status:         model.StatusPending,
		NextRunAt:      now,
		CreatedAt:      now,
		UpdatedAt:      now,
		Source:         cmp.Or(in.Source, model.SourceGrafanaAlert),
		AlertGroupKey:  &groupKey,
		AlertStartedAt: &started,
		AlertPayload:   in.Payload,
	}, "", nil
}

// downstream returns every allowed service reachable from roots through
// the call graph, excluding the roots: breadth-first, each level sorted,
// so the order is deterministic and closer services come first.
func downstream(roots []string, graph map[string][]string, allowed map[string]bool) []string {
	seen := make(map[string]bool, len(roots))
	for _, r := range roots {
		seen[r] = true
	}
	var out []string
	level := roots
	for len(level) > 0 {
		var next []string
		for _, svc := range level {
			for _, callee := range graph[svc] {
				if !seen[callee] && allowed[callee] {
					seen[callee] = true
					next = append(next, callee)
				}
			}
		}
		slices.Sort(next)
		out = append(out, next...)
		level = next
	}
	return out
}

func alertTitle(firing []AlertItem) string {
	var names []string
	for _, a := range firing {
		if n := a.Labels["alertname"]; n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "Alert firing"
	}
	slices.Sort(names)
	return "Alert: " + strings.Join(names, ", ")
}

// alertDescription is what the model reads as the symptom: which services
// alerted, the alerts' own summaries, and which services were added.
func alertDescription(firing []AlertItem, alerting, called []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Alert firing for: %s.", strings.Join(alerting, ", "))
	var seen []string
	for _, a := range firing {
		for _, key := range []string{"summary", "description"} {
			if v := strings.TrimSpace(a.Annotations[key]); v != "" && !slices.Contains(seen, v) {
				seen = append(seen, v)
				b.WriteString("\n- " + v)
			}
		}
	}
	if len(called) > 0 {
		fmt.Fprintf(&b, "\nAlso investigated, as services they call: %s.", strings.Join(called, ", "))
	}
	return b.String()
}

// truncate cuts s to at most n bytes without splitting a UTF-8 character.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
