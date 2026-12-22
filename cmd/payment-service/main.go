package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type ctxKey string

const reqIDKey ctxKey = "req_id"

// 0 = normal, 1 = timeout, 2 = error, 3 = bad response body
var failMode atomic.Int32

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /control", controlHandler)
	mux.HandleFunc("POST /payment", paymentHandler)

	slog.Info("payment-service starting", "addr", ":8082")
	if err := http.ListenAndServe(":8082", withRequestID(mux)); err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

func controlHandler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Query().Get("mode") {
	case "timeout":
		failMode.Store(1)
	case "error":
		failMode.Store(2)
	case "badresponse":
		failMode.Store(3)
	case "reset":
		failMode.Store(0)
	default:
		http.Error(w, "unknown mode; use: timeout, error, badresponse, reset", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func paymentHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := reqIDFromCtx(ctx)

	var req struct {
		OrderID string  `json:"orderId"`
		Amount  float64 `json:"amount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	slog.InfoContext(ctx, "processing payment",
		"request_id", reqID,
		"order_id", req.OrderID,
		"amount", req.Amount,
	)

	switch failMode.Load() {
	case 1: // timeout — sleep longer than the caller's HTTP client timeout (5s)
		slog.WarnContext(ctx, "timeout mode active, sleeping",
			"request_id", reqID,
			"order_id", req.OrderID,
		)
		time.Sleep(10 * time.Second)
		// caller will have already timed out; this response is never read
		w.WriteHeader(http.StatusGatewayTimeout)
		return

	case 2: // error
		slog.ErrorContext(ctx, "payment declined",
			"request_id", reqID,
			"order_id", req.OrderID,
			"reason", "simulated decline",
		)
		http.Error(w, `{"error":"payment declined"}`, http.StatusInternalServerError)
		return

	case 3: // bad response body
		slog.WarnContext(ctx, "returning malformed response body",
			"request_id", reqID,
			"order_id", req.OrderID,
		)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not valid json }{{{")) //nolint:errcheck
		return
	}

	slog.InfoContext(ctx, "payment approved",
		"request_id", reqID,
		"order_id", req.OrderID,
		"amount", req.Amount,
	)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
		"orderId": req.OrderID,
		"status":  "approved",
	})
}

func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if id == "" {
			id = uuid.New().String()
		}
		w.Header().Set("X-Request-ID", id)
		ctx := context.WithValue(r.Context(), reqIDKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func reqIDFromCtx(ctx context.Context) string {
	id, _ := ctx.Value(reqIDKey).(string)
	return id
}
