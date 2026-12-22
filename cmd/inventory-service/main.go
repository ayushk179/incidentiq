package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"

	"github.com/google/uuid"
)

type ctxKey string

const reqIDKey ctxKey = "req_id"

// 0 = normal, 1 = error
var failMode atomic.Int32

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /control", controlHandler)
	mux.HandleFunc("POST /reserve", reserveHandler)

	slog.Info("inventory-service starting", "addr", ":8083")
	if err := http.ListenAndServe(":8083", withRequestID(mux)); err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

func controlHandler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Query().Get("mode") {
	case "error":
		failMode.Store(1)
	case "reset":
		failMode.Store(0)
	default:
		http.Error(w, "unknown mode; use: error, reset", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func reserveHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := reqIDFromCtx(ctx)

	var req struct {
		OrderID string `json:"orderId"`
		Item    string `json:"item"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	slog.InfoContext(ctx, "reserving inventory",
		"request_id", reqID,
		"order_id", req.OrderID,
		"item", req.Item,
	)

	if failMode.Load() == 1 {
		slog.ErrorContext(ctx, "inventory unavailable",
			"request_id", reqID,
			"order_id", req.OrderID,
			"item", req.Item,
			"reason", "simulated out-of-stock",
		)
		http.Error(w, `{"error":"item out of stock"}`, http.StatusInternalServerError)
		return
	}

	slog.InfoContext(ctx, "inventory reserved",
		"request_id", reqID,
		"order_id", req.OrderID,
		"item", req.Item,
	)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
		"orderId": req.OrderID,
		"item":    req.Item,
		"status":  "reserved",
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
