package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/ayushk179/incidentiq/internal/alert"
	"github.com/ayushk179/incidentiq/internal/middleware"
	"github.com/ayushk179/incidentiq/internal/model"
	"github.com/ayushk179/incidentiq/internal/service"
)

// MaxAlertBody is larger than the API's 64 KiB default: a notification
// carries every alert in its group with labels and annotations. The route
// is exempt from middleware.BodyLimit and enforces this itself.
const MaxAlertBody = 1 << 20

// AlertHandler receives Grafana Alerting webhooks.
// AlertObserver counts deliveries by outcome (metrics).
type AlertObserver interface{ Alert(outcome string) }

type noAlertObserver struct{}

func (noAlertObserver) Alert(string) {}

type AlertHandler struct {
	obs             AlertObserver
	svc             service.IncidentService
	verifier        alert.Verifier
	signatureHeader string
	timestampHeader string
}

func NewAlertHandler(svc service.IncidentService, v alert.Verifier, signatureHeader, timestampHeader string, obs AlertObserver) *AlertHandler {
	if obs == nil {
		obs = noAlertObserver{}
	}
	return &AlertHandler{svc: svc, verifier: v, signatureHeader: signatureHeader, timestampHeader: timestampHeader, obs: obs}
}

type alertResponse struct {
	Outcome    service.AlertOutcome `json:"outcome"`
	IncidentID string               `json:"incidentId,omitempty"`
	Status     string               `json:"status,omitempty"`
	Reason     string               `json:"reason,omitempty"`
}

// Grafana handles POST /api/v1/alerts/grafana.
//
// Status codes are chosen for the sender's retry logic: 202 created; 200
// for duplicates and deliberate skips (a retry would change nothing);
// 400/401/413 for requests that will never succeed as sent.
func (h *AlertHandler) Grafana(w http.ResponseWriter, r *http.Request) {
	log := slog.With("request_id", middleware.RequestIDFromContext(r.Context()))

	// Read the exact bytes first: the signature covers them, so the body
	// must not be decoded (or re-encoded) before it is verified.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxAlertBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		h.obs.Alert("invalid")
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request body exceeds limit")
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "request body could not be read")
		return
	}
	if err := h.verifier.Verify(body, r.Header.Get(h.timestampHeader), r.Header.Get(h.signatureHeader)); err != nil {
		// The reason is logged, not returned: a caller probing the endpoint
		// learns nothing about which check failed.
		h.obs.Alert("rejected")
		log.Warn("alert webhook rejected", "reason", err.Error(), "remote_addr", r.RemoteAddr)
		writeError(w, http.StatusUnauthorized, "INVALID_SIGNATURE", "signature verification failed")
		return
	}

	var n alert.Notification
	if err := json.Unmarshal(body, &n); err != nil {
		h.obs.Alert("invalid")
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body is not a valid alert notification")
		return
	}
	in := service.AlertInput{
		Source:   model.SourceGrafanaAlert,
		GroupKey: n.GroupKey,
		Firing:   n.Status == "firing",
		Payload:  body,
	}
	for _, a := range n.Alerts {
		in.Alerts = append(in.Alerts, service.AlertItem{
			Firing: a.Status == "firing", Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt,
		})
	}
	if n.TruncatedAlerts > 0 {
		log.Warn("alert notification was truncated by the sender; some alerts are missing",
			"truncated_alerts", n.TruncatedAlerts, "group_key", n.GroupKey)
	}

	res, err := h.svc.CreateFromAlert(r.Context(), in)
	if err != nil {
		h.obs.Alert("error") // includes a missing groupKey (400)
		handleServiceError(w, err)
		return
	}
	h.obs.Alert(string(res.Outcome))
	log.Info("alert webhook handled", "outcome", res.Outcome, "reason", res.SkipReason,
		"group_key", n.GroupKey, "alerts", len(n.Alerts))

	switch res.Outcome {
	case service.AlertCreated:
		w.Header().Set("Location", "/api/v1/incidents/"+res.Incident.ID.String())
		writeJSON(w, http.StatusAccepted, alertResponse{Outcome: res.Outcome,
			IncidentID: res.Incident.ID.String(), Status: string(res.Incident.Status)})
	case service.AlertDuplicate:
		writeJSON(w, http.StatusOK, alertResponse{Outcome: res.Outcome,
			IncidentID: res.Incident.ID.String(), Status: string(res.Incident.Status)})
	default:
		writeJSON(w, http.StatusOK, alertResponse{Outcome: res.Outcome, Reason: res.SkipReason})
	}
}
