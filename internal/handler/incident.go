package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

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

	result, err := h.svc.List(r.Context(), repository.ListParams{
		Limit:  limit,
		Status: statusFilter,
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
	var ve *service.ValidationError
	switch {
	case errors.As(err, &ve):
		details := make([]errorDetail, len(ve.Details))
		for i, d := range ve.Details {
			details[i] = errorDetail{Field: d.Field, Issue: d.Issue}
		}
		writeError(w, http.StatusBadRequest, "VALIDATION_FAILED", "request validation failed", details...)
	case errors.Is(err, repository.ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "incident not found")
	case errors.Is(err, repository.ErrConflict):
		writeError(w, http.StatusConflict, "INVALID_STATE", "incident is not in a retryable state")
	default:
		slog.Error("internal error", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "an internal error occurred")
	}
}
