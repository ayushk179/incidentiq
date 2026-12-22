package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type ctxKey string

const reqIDKey ctxKey = "req_id"

// 0 = normal, 1 = panic on next request
var failMode atomic.Int32

var httpClient = &http.Client{Timeout: 5 * time.Second}

func main() {
	paymentURL := getEnv("PAYMENT_SERVICE_URL", "http://localhost:8082")
	inventoryURL := getEnv("INVENTORY_SERVICE_URL", "http://localhost:8083")

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /control", controlHandler)
	mux.HandleFunc("POST /order", orderHandler(paymentURL, inventoryURL))

	handler := withRecovery(withRequestID(mux))

	slog.Info("order-service starting", "addr", ":8081")
	if err := http.ListenAndServe(":8081", handler); err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

func controlHandler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Query().Get("mode") {
	case "panic":
		failMode.Store(1)
	case "reset":
		failMode.Store(0)
	default:
		http.Error(w, "unknown mode; use: panic, reset", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

type orderReq struct {
	OrderID string  `json:"orderId"`
	Amount  float64 `json:"amount"`
	Item    string  `json:"item"`
}

func orderHandler(paymentURL, inventoryURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		reqID := reqIDFromCtx(ctx)

		var req orderReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			slog.ErrorContext(ctx, "decode order request", "error", err, "request_id", reqID)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		slog.InfoContext(ctx, "received order",
			"request_id", reqID,
			"order_id", req.OrderID,
			"amount", req.Amount,
			"item", req.Item,
		)

		if failMode.Load() == 1 {
			slog.ErrorContext(ctx, "triggering panic for scenario E", "request_id", reqID, "order_id", req.OrderID)
			panic(fmt.Sprintf("scenario E: intentional panic for order %s", req.OrderID))
		}

		if err := callPayment(ctx, paymentURL, req.OrderID, req.Amount); err != nil {
			slog.ErrorContext(ctx, "payment failed",
				"request_id", reqID,
				"order_id", req.OrderID,
				"error", err,
			)
			http.Error(w, `{"error":"payment failed"}`, http.StatusBadGateway)
			return
		}
		slog.InfoContext(ctx, "payment completed", "request_id", reqID, "order_id", req.OrderID)

		if err := callInventory(ctx, inventoryURL, req.OrderID, req.Item); err != nil {
			slog.ErrorContext(ctx, "inventory reservation failed",
				"request_id", reqID,
				"order_id", req.OrderID,
				"error", err,
			)
			http.Error(w, `{"error":"inventory failed"}`, http.StatusBadGateway)
			return
		}
		slog.InfoContext(ctx, "inventory reserved", "request_id", reqID, "order_id", req.OrderID)

		slog.InfoContext(ctx, "order completed", "request_id", reqID, "order_id", req.OrderID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"orderId": req.OrderID, "status": "created"})
	}
}

func callPayment(ctx context.Context, baseURL, orderID string, amount float64) error {
	body, _ := json.Marshal(map[string]any{"orderId": orderID, "amount": amount})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/payment", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", reqIDFromCtx(ctx))

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("payment-service unreachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("payment-service returned %d", resp.StatusCode)
	}
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("payment-service bad response body: %w", err)
	}
	return nil
}

func callInventory(ctx context.Context, baseURL, orderID, item string) error {
	body, _ := json.Marshal(map[string]any{"orderId": orderID, "item": item})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/reserve", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", reqIDFromCtx(ctx))

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("inventory-service unreachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("inventory-service returned %d", resp.StatusCode)
	}
	return nil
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

func withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				reqID := reqIDFromCtx(r.Context())
				slog.Error("panic recovered", "panic", rec, "request_id", reqID)
				http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func reqIDFromCtx(ctx context.Context) string {
	id, _ := ctx.Value(reqIDKey).(string)
	return id
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
