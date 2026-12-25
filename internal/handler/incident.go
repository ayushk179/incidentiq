package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/ayushk179/incidentiq/internal/middleware"
	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/repository"
	"github.com/ayushk179/incidentiq/internal/service"
)

type IncidentHandler struct {
	svc service.IncidentService
}

func NewIncidentHandler(svc service.IncidentService) *IncidentHandler {
	return &IncidentHandler{svc: svc}
}

// --- Create ---

type createRequest struct {
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Services    []string  `json:"services"`
	RequestID   *string   `json:"requestId"`
	StartTime   time.Time `json:"startTime"`
	EndTime     time.Time `json:"endTime"`
}

type createResponse struct {
	IncidentID string `json:"incidentId"`
	Status     string `json:"status"`
}

func (h *IncidentHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request body exceeds limit")
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body is not valid JSON")
		return
	}

	inc, err := h.svc.Create(r.Context(), service.CreateIncidentInput{
		Title:       req.Title,
		Description: req.Description,
		Services:    req.Services,
		RequestID:   req.RequestID,
		WindowStart: req.StartTime,
		WindowEnd:   req.EndTime,
		CreatedBy:   middleware.ClientIDFromContext(r.Context()),
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}

	w.Header().Set("Location", "/api/v1/incidents/"+inc.ID.String())
	writeJSON(w, http.StatusAccepted, createResponse{
		IncidentID: inc.ID.String(),
		Status:     string(inc.Status),
	})
}

// --- Get ---

func (h *IncidentHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(w, r.PathValue("id"))
	if !ok {
		return
	}

	inc, err := h.svc.Get(r.Context(), id)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, inc)
}

// --- List ---

type listResponse struct {
	Items      []*model.Incident `json:"items"`
	NextCursor string            `json:"nextCursor,omitempty"`
}

func (h *IncidentHandler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	limit := 20
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", "limit must be an integer between 1 and 100")
			return
		}
		limit = n
	}

	var statusFilter *model.Status
	if s := q.Get("status"); s != "" {
		st := model.Status(s)
		switch st {
		case model.StatusPending, model.StatusInProgress, model.StatusCompleted, model.StatusFailed:
			statusFilter = &st
		default:
			writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", "invalid status value")
			return
		}
	}

	var sourceFilter *model.Source
	if s := q.Get("source"); s != "" {
		src := model.Source(s)
		if src != model.SourceAPI && src != model.SourceGrafanaAlert {
			writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", "invalid source value")
			return
		}
		sourceFilter = &src
	}

	result, err := h.svc.List(r.Context(), repository.ListParams{
		Limit:  limit,
		Status: statusFilter,
		Source: sourceFilter,
		Cursor: q.Get("cursor"),
	})
	if err != nil {
		handleServiceError(w, err)
		return
	}

	items := result.Items
	if items == nil {
		items = []*model.Incident{}
	}
	writeJSON(w, http.StatusOK, listResponse{Items: items, NextCursor: result.NextCursor})
}

// --- Retry ---

func (h *IncidentHandler) Retry(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(w, r.PathValue("id"))
	if !ok {
		return
	}

	inc, err := h.svc.Retry(r.Context(), id)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	writeJSON(w, http.StatusAccepted, createResponse{
		IncidentID: inc.ID.String(),
		Status:     string(inc.Status),
	})
}

// --- Report ---

// reportResponse is the stored report plus its run metadata. Report and
// LogCoverage are already JSON in the database; json.RawMessage embeds
// them as-is instead of decoding and re-encoding.
type reportResponse struct {
	IncidentID       string          `json:"incidentId"`
	RunNumber        int             `json:"runNumber"`
	Verdict          model.Verdict   `json:"verdict"`
	Summary          string          `json:"summary"`
	AffectedServices []string        `json:"affectedServices"`
	Report           json.RawMessage `json:"report"`
	LogCoverage      json.RawMessage `json:"logCoverage"`
	DurationMS       int             `json:"durationMs"`
	LLMProvider      string          `json:"llmProvider"`
	LLMModel         string          `json:"llmModel"`
	PromptTokens     *int            `json:"promptTokens,omitempty"`
	CompletionTokens *int            `json:"completionTokens,omitempty"`
	CreatedAt        time.Time       `json:"createdAt"`
}

func (h *IncidentHandler) Report(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(w, r.PathValue("id"))
	if !ok {
		return
	}

	rep, err := h.svc.GetReport(r.Context(), id)
	if err != nil {
		handleServiceError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, reportResponse{
		IncidentID:       rep.IncidentID.String(),
		RunNumber:        rep.RunNumber,
		Verdict:          rep.Verdict,
		Summary:          rep.Summary,
		AffectedServices: rep.AffectedServices,
		Report:           rep.Report,
		LogCoverage:      rep.LogCoverage,
		DurationMS:       rep.DurationMS,
		LLMProvider:      rep.LLMProvider,
		LLMModel:         rep.LLMModel,
		PromptTokens:     rep.PromptTokens,
		CompletionTokens: rep.CompletionTokens,
		CreatedAt:        rep.CreatedAt,
	})
}

// --- helpers ---

func parseUUID(w http.ResponseWriter, s string) (uuid.UUID, bool) {
	id, err := uuid.Parse(s)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "id must be a valid UUID")
		return uuid.UUID{}, false
	}
	return id, true
}

func handleServiceError(w http.ResponseWriter, err error) {
	var (
		ve       *service.ValidationError
		notReady *service.ReportNotReadyError
	)
	switch {
	case errors.As(err, &notReady):
		writeJSON(w, http.StatusConflict, errorResponse{Error: errorBody{
			Code:    "REPORT_NOT_READY",
			Message: "the investigation has not completed",
			Status:  string(notReady.Status),
		}})
	case errors.As(err, &ve):
		details := make([]errorDetail, len(ve.Details))
		for i, d := range ve.Details {
			details[i] = errorDetail{Field: d.Field, Issue: d.Issue}
		}
		writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", "request validation failed", details...)
	case errors.Is(err, repository.ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "incident not found")
	case errors.Is(err, repository.ErrInvalidCursor):
		writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", "cursor is invalid; use nextCursor from a previous response")
	case errors.Is(err, repository.ErrConflict):
		writeError(w, http.StatusConflict, "INVALID_STATE", "incident is not in a retryable state")
	default:
		slog.Error("internal error", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "an internal error occurred")
	}
}
