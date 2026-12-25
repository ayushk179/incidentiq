package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
)

type contextKey string

const (
	requestIDKey   contextKey = "request_id"
	requestInfoKey contextKey = "request_info"
)

// requestInfo is filled in by inner middleware for AccessLog to log. A
// value added with context.WithValue inside the chain is invisible to
// outer middleware (each WithValue makes a new, child context), so
// AccessLog puts a pointer in the context and reads it back afterwards.
type requestInfo struct {
	clientID string
}

// RequestIDFromContext returns the request ID stored by the RequestID middleware.
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// Chain composes middlewares so the first listed is the outermost (executed first).
func Chain(h http.Handler, middlewares ...func(http.Handler) http.Handler) http.Handler {
	for i := len(middlewares) - 1; i >= 0; i-- {
		h = middlewares[i](h)
	}
	return h
}

// Recovery catches panics, logs them, and returns 500 instead of crashing the server.
func Recovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic recovered", "panic", rec, "request_id", RequestIDFromContext(r.Context()))
				http.Error(w, `{"error":{"code":"INTERNAL_ERROR","message":"internal server error"}}`, http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// RequestID reads X-Request-ID from the request or generates one, stores it in context,
// and echoes it in the response header.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if id == "" {
			id = uuid.New().String()
		}
		w.Header().Set("X-Request-ID", id)
		ctx := context.WithValue(r.Context(), requestIDKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// responseWriter wraps http.ResponseWriter to capture the status code for logging.
type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(status int) {
	rw.status = status
	rw.ResponseWriter.WriteHeader(status)
}

// AccessLog logs method, path, status, and duration after each request.
func AccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}
		info := &requestInfo{}
		next.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), requestInfoKey, info)))
		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", RequestIDFromContext(r.Context()),
		}
		if info.clientID != "" {
			attrs = append(attrs, "client_id", info.clientID)
		}
		slog.Info("request", attrs...)
	})
}

// BodyLimit caps the request body at 64 KB to prevent memory exhaustion.
// Handlers must check for *http.MaxBytesError when decoding the body.
func BodyLimit(next http.Handler) http.Handler { return BodyLimitExcept()(next) }

// BodyLimitExcept is BodyLimit for every path except the ones listed
// (exact match), whose handlers must enforce their own limit. A limit set
// inside a handler cannot raise this one: it would read from a body that
// is already capped here.
func BodyLimitExcept(paths ...string) func(http.Handler) http.Handler {
	const maxBytes = 64 * 1024
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			exempt := false
			for _, p := range paths {
				exempt = exempt || r.URL.Path == p
			}
			if !exempt {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}
