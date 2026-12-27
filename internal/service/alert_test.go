package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ayushk179/incidentiq/internal/config"
	"github.com/ayushk179/incidentiq/internal/model"
)

// alertCfg: a deeper call graph than the demo, to exercise expansion.
// gateway -> checkout -> payments -> ledger; checkout -> inventory.
var alertCfg = &config.Config{
	AllowedServices: []string{"gateway", "checkout", "payments", "ledger", "inventory", "search"},
	ServiceDependencies: map[string][]string{
		"gateway":  {"checkout", "search"},
		"checkout": {"payments", "inventory"},
		"payments": {"ledger", "unlisted"},
	},
	MaxWindow:         time.Hour,
	AlertLookback:     10 * time.Minute,
	AlertServiceLabel: "service",
}

func firing(service string, startsAt time.Time, annotations ...string) AlertItem {
	a := AlertItem{Firing: true, StartsAt: startsAt,
		Labels:      map[string]string{"alertname": "HighErrorRate", "service": service},
		Annotations: map[string]string{}}
	if len(annotations) > 0 {
		a.Annotations["summary"] = annotations[0]
	}
	return a
}

func TestPlanAlert(t *testing.T) {
	t.Parallel()
	svc := NewIncidentService(&fakeRepo{}, alertCfg)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	t0 := now.Add(-3 * time.Minute)

	tests := []struct {
		name         string
		in           AlertInput
		wantSkip     string
		wantServices []string
		wantStart    time.Time // window start
		wantStarted  time.Time // episode start (idempotency key)
		wantDesc     []string  // substrings of the description
	}{
		{
			name:     "resolved notifications are skipped",
			in:       AlertInput{GroupKey: "g", Firing: false, Alerts: []AlertItem{firing("checkout", t0)}},
			wantSkip: "resolved",
		},
		{
			name:     "a firing group whose alerts all resolved is skipped",
			in:       AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{{Firing: false, Labels: map[string]string{"service": "checkout"}}}},
			wantSkip: "no_firing_alerts",
		},
		{
			name:     "services outside the allow-list are ignored; none left: skipped",
			in:       AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{firing("billing", t0), firing("", t0)}},
			wantSkip: "no_known_services",
		},
		{
			name: "alerting service plus everything downstream, nearest first; unknown callees dropped",
			in:   AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{firing("gateway", t0, "5xx rate above 5%")}},
			// level 1: checkout, search; level 2: inventory, payments; level 3: ledger
			wantServices: []string{"gateway", "checkout", "search", "inventory", "payments", "ledger"},
			wantStart:    t0.Add(-10 * time.Minute),
			wantStarted:  t0,
			wantDesc: []string{"Alert firing for: gateway.", "- 5xx rate above 5%",
				"Also investigated, as services they call: checkout, search, inventory, payments, ledger."},
		},
		{
			name: "several alerting services: sorted, deduplicated, earliest start wins",
			in: AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{
				firing("payments", t0, "payment errors"), firing("checkout", t0.Add(-time.Minute), "payment errors"),
				firing("payments", t0.Add(time.Minute)),
			}},
			wantServices: []string{"checkout", "payments", "inventory", "ledger"},
			wantStart:    t0.Add(-11 * time.Minute),
			wantStarted:  t0.Add(-time.Minute),
			wantDesc:     []string{"Alert firing for: checkout, payments.", "- payment errors"},
		},
		{
			name:         "a long-firing alert is capped to the most recent MaxWindow",
			in:           AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{firing("ledger", now.Add(-3*time.Hour))}},
			wantServices: []string{"ledger"},
			wantStart:    now.Add(-time.Hour),
			wantStarted:  now.Add(-3 * time.Hour),
		},
		{
			name:         "a start in the future (sender clock skew) is clamped",
			in:           AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{firing("ledger", now.Add(20*time.Minute))}},
			wantServices: []string{"ledger"},
			wantStart:    now.Add(-10 * time.Minute),
			wantStarted:  now.Add(20 * time.Minute),
		},
		{
			name:         "the episode start is truncated to microseconds (database precision)",
			in:           AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{firing("ledger", t0.Add(1234567*time.Nanosecond))}},
			wantServices: []string{"ledger"},
			wantStart:    t0.Add(1234 * time.Microsecond).Add(-10 * time.Minute),
			wantStarted:  t0.Add(1234 * time.Microsecond),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inc, skip, err := svc.planAlert(tt.in, now)
			if err != nil {
				t.Fatal(err)
			}
			if skip != tt.wantSkip {
				t.Fatalf("skip = %q, want %q", skip, tt.wantSkip)
			}
			if skip != "" {
				return
			}
			if !slices.Equal(inc.Services, tt.wantServices) {
				t.Errorf("services = %v, want %v", inc.Services, tt.wantServices)
			}
			if !inc.WindowStart.Equal(tt.wantStart) || !inc.WindowEnd.Equal(now) {
				t.Errorf("window = %s..%s, want %s..%s", inc.WindowStart, inc.WindowEnd, tt.wantStart, now)
			}
			if !inc.AlertStartedAt.Equal(tt.wantStarted) {
				t.Errorf("alert started = %s, want %s", inc.AlertStartedAt, tt.wantStarted)
			}
			if inc.Source != model.SourceGrafanaAlert || *inc.AlertGroupKey != "g" || inc.Title != "Alert: HighErrorRate" {
				t.Errorf("source %q, group %q, title %q", inc.Source, *inc.AlertGroupKey, inc.Title)
			}
			for _, d := range tt.wantDesc {
				if !strings.Contains(inc.Description, d) {
					t.Errorf("description lacks %q:\n%s", d, inc.Description)
				}
			}
		})
	}
}

func TestPlanAlertRequiresGroupKey(t *testing.T) {
	t.Parallel()
	_, _, err := NewIncidentService(&fakeRepo{}, alertCfg).planAlert(AlertInput{Firing: true}, time.Now())
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Errorf("err = %v, want a ValidationError", err)
	}
}

func TestTruncateKeepsUTF8(t *testing.T) {
	t.Parallel()
	if got := truncate("héllo", 2); got != "h" {
		t.Errorf("truncate = %q, want %q (é is 2 bytes and must not be split)", got, "h")
	}
}

// sinceRepo records what CreateFromAlert was given.
type sinceRepo struct {
	fakeRepo
	started, since time.Time
}

func (r *sinceRepo) CreateFromAlert(_ context.Context, inc *model.Incident, since time.Time) (bool, error) {
	r.started, r.since = *inc.AlertStartedAt, since
	return true, nil
}

// An alert that resolved in this very notification still shows when the
// episode had begun: the repository uses it to tell a continuing episode
// from a new one.
func TestCreateFromAlertPassesEarliestStartOfAnyAlert(t *testing.T) {
	t.Parallel()
	repo := &sinceRepo{}
	a := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Microsecond)
	resolved := firing("checkout", a)
	resolved.Firing = false
	in := AlertInput{GroupKey: "g", Firing: true, Alerts: []AlertItem{resolved, firing("checkout", a.Add(2*time.Minute))}}
	if _, err := NewIncidentService(repo, alertCfg).CreateFromAlert(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if !repo.started.Equal(a.Add(2*time.Minute)) || !repo.since.Equal(a) {
		t.Errorf("episode start %v, since %v; want %v and %v", repo.started, repo.since, a.Add(2*time.Minute), a)
	}
}
