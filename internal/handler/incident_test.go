package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
	"github.com/ayushk179/incidentiq/internal/service"
)

// fakeService embeds the interface and overrides only GetReport. Calling
// any other method panics (nil embedded value), which is fine: these tests
// must not reach them. A common Go trick for faking a big interface;
// there is no Mockito, and a hand-written fake stays readable.
type fakeService struct {
	service.IncidentService
	report *model.InvestigationReport
	err    error
}

func (f *fakeService) List(context.Context, repository.ListParams) (*repository.ListResult, error) {
	return nil, f.err
}

// A cursor the repository cannot decode is the client's mistake: 400, not 500.
func TestListInvalidCursor(t *testing.T) {
	t.Parallel()
	svc := &fakeService{err: fmt.Errorf("service: list incidents: repository: %w: bad base64", repository.ErrInvalidCursor)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/incidents", NewIncidentHandler(svc).List)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/incidents?cursor=not-a-cursor", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"VALIDATION_FAILED"`) {
		t.Errorf("got %d %s, want 400 VALIDATION_FAILED", rec.Code, rec.Body.String())
	}
}

func (f *fakeService) GetReport(context.Context, uuid.UUID) (*model.InvestigationReport, error) {
	return f.report, f.err
}

func serveReport(t *testing.T, svc service.IncidentService, id string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/incidents/{id}/report", NewIncidentHandler(svc).Report)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+id+"/report", nil))
	return rec
}

func TestReport(t *testing.T) {
	t.Parallel()
	incID := uuid.New()
	tokens := 7
	stored := &model.InvestigationReport{
		IncidentID: incID, RunNumber: 1, Verdict: model.VerdictRootCauseIdentified,
		Summary: "payment timed out", AffectedServices: []string{"payment-service"},
		Report:      json.RawMessage(`{"verdict":"ROOT_CAUSE_IDENTIFIED","hypotheses":[]}`),
		LogCoverage: json.RawMessage(`{"lines":3}`),
		DurationMS:  12, LLMProvider: "mock", LLMModel: "heuristic-v1", PromptTokens: &tokens,
		CreatedAt: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
	}

	tests := []struct {
		name       string
		id         string
		svc        *fakeService
		wantStatus int
		wantBody   []string // substrings
	}{
		{
			name: "completed", id: incID.String(), svc: &fakeService{report: stored}, wantStatus: http.StatusOK,
			wantBody: []string{
				`"incidentId":"` + incID.String() + `"`, `"runNumber":1`, `"verdict":"ROOT_CAUSE_IDENTIFIED"`,
				// stored JSON is embedded as-is, not as an escaped string
				`"report":{"verdict":"ROOT_CAUSE_IDENTIFIED","hypotheses":[]}`, `"logCoverage":{"lines":3}`,
				`"promptTokens":7`, `"llmProvider":"mock"`,
			},
		},
		{
			name: "not ready carries the current status", id: incID.String(),
			svc:        &fakeService{err: fmt.Errorf("wrapped: %w", &service.ReportNotReadyError{Status: model.StatusInProgress})},
			wantStatus: http.StatusConflict,
			wantBody:   []string{`"code":"REPORT_NOT_READY"`, `"status":"IN_PROGRESS"`},
		},
		{
			name: "unknown incident", id: incID.String(),
			svc:        &fakeService{err: fmt.Errorf("wrapped: %w", repository.ErrNotFound)},
			wantStatus: http.StatusNotFound, wantBody: []string{`"code":"NOT_FOUND"`},
		},
		{
			name: "bad id", id: "not-a-uuid", svc: &fakeService{},
			wantStatus: http.StatusBadRequest, wantBody: []string{`"code":"INVALID_ID"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := serveReport(t, tt.svc, tt.id)
			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d; body %s", rec.Code, tt.wantStatus, rec.Body)
			}
			for _, want := range tt.wantBody {
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("body missing %s\n%s", want, rec.Body)
				}
			}
			if strings.Contains(rec.Body.String(), "completionTokens") {
				t.Error("nil token count must be omitted")
			}
		})
	}
}
