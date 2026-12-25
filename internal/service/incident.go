package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/config"
	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

const (
	maxTitleLen        = 200
	maxDescriptionLen  = 2000
	clockSkewTolerance = 5 * time.Second
)

// CreateIncidentInput carries the caller-supplied fields for a new incident.
// ID, status, and timestamps are set by the service, not the caller.
type CreateIncidentInput struct {
	Title       string
	Description string
	Services    []string
	RequestID   *string
	WindowStart time.Time
	WindowEnd   time.Time
	CreatedBy   string // authenticated API client; "" when auth is disabled
}

type IncidentService interface {
	Create(ctx context.Context, in CreateIncidentInput) (*model.Incident, error)
	Get(ctx context.Context, id uuid.UUID) (*model.Incident, error)
	List(ctx context.Context, params repository.ListParams) (*repository.ListResult, error)
	Retry(ctx context.Context, id uuid.UUID) (*model.Incident, error)
	GetReport(ctx context.Context, id uuid.UUID) (*model.InvestigationReport, error)
	CreateFromAlert(ctx context.Context, in AlertInput) (*AlertResult, error)
}

// compile-time check
var _ IncidentService = (*Service)(nil)

type Service struct {
	repo repository.IncidentRepository
	cfg  *config.Config
}

func NewIncidentService(repo repository.IncidentRepository, cfg *config.Config) *Service {
	return &Service{repo: repo, cfg: cfg}
}

func (s *Service) Create(ctx context.Context, in CreateIncidentInput) (*model.Incident, error) {
	if err := s.validate(in); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	inc := &model.Incident{
		ID:          uuid.New(),
		Title:       in.Title,
		Description: in.Description,
		Services:    in.Services,
		RequestID:   in.RequestID,
		WindowStart: in.WindowStart,
		WindowEnd:   in.WindowEnd,
		Status:      model.StatusPending,
		NextRunAt:   now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if in.CreatedBy != "" {
		inc.CreatedBy = &in.CreatedBy
	}

	if err := s.repo.Create(ctx, inc); err != nil {
		return nil, fmt.Errorf("service: create incident: %w", err)
	}
	return inc, nil
}

func (s *Service) Get(ctx context.Context, id uuid.UUID) (*model.Incident, error) {
	inc, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("service: get incident: %w", err)
	}
	return inc, nil
}

func (s *Service) List(ctx context.Context, params repository.ListParams) (*repository.ListResult, error) {
	result, err := s.repo.List(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("service: list incidents: %w", err)
	}
	return result, nil
}

func (s *Service) Retry(ctx context.Context, id uuid.UUID) (*model.Incident, error) {
	inc, err := s.repo.Retry(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("service: retry incident: %w", err)
	}
	return inc, nil
}

// GetReport returns the report of a COMPLETED incident. For any other
// status it returns *ReportNotReadyError; COMPLETED is terminal and its
// report is written in the same transaction, so it always has one.
func (s *Service) GetReport(ctx context.Context, id uuid.UUID) (*model.InvestigationReport, error) {
	inc, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("service: get report: %w", err)
	}
	if inc.Status != model.StatusCompleted {
		return nil, &ReportNotReadyError{Status: inc.Status}
	}
	rep, err := s.repo.GetLatestReport(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("service: get report: %w", err)
	}
	return rep, nil
}

func (s *Service) validate(in CreateIncidentInput) error {
	ve := &ValidationError{}

	if len(in.Title) == 0 {
		ve.add("title", "required")
	} else if len(in.Title) > maxTitleLen {
		ve.add("title", fmt.Sprintf("exceeds maximum length of %d", maxTitleLen))
	}

	if len(in.Description) == 0 {
		ve.add("description", "required")
	} else if len(in.Description) > maxDescriptionLen {
		ve.add("description", fmt.Sprintf("exceeds maximum length of %d", maxDescriptionLen))
	}

	if len(in.Services) == 0 {
		ve.add("services", "required")
	} else {
		allowed := make(map[string]bool, len(s.cfg.AllowedServices))
		for _, svc := range s.cfg.AllowedServices {
			allowed[svc] = true
		}
		for _, svc := range in.Services {
			if !allowed[svc] {
				ve.add("services", fmt.Sprintf("unknown service %q", svc))
			}
		}
	}

	if in.WindowStart.IsZero() {
		ve.add("startTime", "required")
	} else if in.WindowStart.After(time.Now().Add(clockSkewTolerance)) {
		ve.add("startTime", "must not be in the future")
	}

	if in.WindowEnd.IsZero() {
		ve.add("endTime", "required")
	} else if !in.WindowStart.IsZero() {
		if !in.WindowEnd.After(in.WindowStart) {
			ve.add("endTime", "must be after startTime")
		} else if in.WindowEnd.Sub(in.WindowStart) > s.cfg.MaxWindow {
			ve.add("endTime", fmt.Sprintf("window exceeds maximum of %s", s.cfg.MaxWindow))
		}
	}

	if ve.hasErrors() {
		return ve
	}
	return nil
}
