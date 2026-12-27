package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/config"
	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
)

var testCfg = &config.Config{
	AllowedServices: []string{"order-service", "payment-service", "inventory-service"},
	MaxWindow:       time.Hour,
}

// fakeRepo satisfies repository.IncidentRepository for unit tests.
type fakeRepo struct{}

func (f *fakeRepo) Create(_ context.Context, _ *model.Incident) error { return nil }
func (f *fakeRepo) CreateFromAlert(_ context.Context, _ *model.Incident, _ time.Time) (bool, error) {
	return true, nil
}
func (f *fakeRepo) Get(_ context.Context, _ uuid.UUID) (*model.Incident, error) {
	return &model.Incident{}, nil
}
func (f *fakeRepo) List(_ context.Context, _ repository.ListParams) (*repository.ListResult, error) {
	return &repository.ListResult{}, nil
}
func (f *fakeRepo) Retry(_ context.Context, _ uuid.UUID) (*model.Incident, error) {
	return &model.Incident{}, nil
}
func (f *fakeRepo) GetLatestReport(_ context.Context, _ uuid.UUID) (*model.InvestigationReport, error) {
	return &model.InvestigationReport{}, nil
}

func validInput() CreateIncidentInput {
	now := time.Now().UTC()
	return CreateIncidentInput{
		Title:       "checkout failure",
		Description: "users unable to complete checkout",
		Services:    []string{"order-service"},
		WindowStart: now.Add(-30 * time.Minute),
		WindowEnd:   now.Add(-1 * time.Minute),
	}
}

func TestCreate_Validation(t *testing.T) {
	t.Parallel()

	svc := NewIncidentService(&fakeRepo{}, testCfg)

	tests := []struct {
		name      string
		modify    func(*CreateIncidentInput)
		wantErr   bool
		wantField string
	}{
		{
			name:    "valid input",
			modify:  func(in *CreateIncidentInput) {},
			wantErr: false,
		},
		{
			name:      "empty title",
			modify:    func(in *CreateIncidentInput) { in.Title = "" },
			wantErr:   true,
			wantField: "title",
		},
		{
			name:      "title too long",
			modify:    func(in *CreateIncidentInput) { in.Title = strings.Repeat("x", maxTitleLen+1) },
			wantErr:   true,
			wantField: "title",
		},
		{
			name:      "empty description",
			modify:    func(in *CreateIncidentInput) { in.Description = "" },
			wantErr:   true,
			wantField: "description",
		},
		{
			name:      "description too long",
			modify:    func(in *CreateIncidentInput) { in.Description = strings.Repeat("x", maxDescriptionLen+1) },
			wantErr:   true,
			wantField: "description",
		},
		{
			name:      "empty services",
			modify:    func(in *CreateIncidentInput) { in.Services = nil },
			wantErr:   true,
			wantField: "services",
		},
		{
			name:      "unknown service",
			modify:    func(in *CreateIncidentInput) { in.Services = []string{"unknown-service"} },
			wantErr:   true,
			wantField: "services",
		},
		{
			name:      "startTime in the future",
			modify:    func(in *CreateIncidentInput) { in.WindowStart = time.Now().Add(10 * time.Second) },
			wantErr:   true,
			wantField: "startTime",
		},
		{
			name:      "endTime before startTime",
			modify:    func(in *CreateIncidentInput) { in.WindowEnd = in.WindowStart.Add(-time.Minute) },
			wantErr:   true,
			wantField: "endTime",
		},
		{
			name: "window too long",
			modify: func(in *CreateIncidentInput) {
				in.WindowStart = time.Now().Add(-2 * time.Hour)
				in.WindowEnd = time.Now().Add(-1 * time.Minute)
			},
			wantErr:   true,
			wantField: "endTime",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := validInput()
			tc.modify(&in)

			_, err := svc.Create(context.Background(), in)

			if !tc.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}

			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("expected *ValidationError, got %T: %v", err, err)
			}

			for _, d := range ve.Details {
				if d.Field == tc.wantField {
					return
				}
			}
			t.Errorf("expected validation error on field %q, got: %+v", tc.wantField, ve.Details)
		})
	}
}
