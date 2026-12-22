package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/ayushk179/incidentiq/internal/config"
	"github.com/ayushk179/incidentiq/internal/db"
	"github.com/ayushk179/incidentiq/internal/handler"
	"github.com/ayushk179/incidentiq/internal/middleware"
	"github.com/ayushk179/incidentiq/internal/repository"
	"github.com/ayushk179/incidentiq/internal/service"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)

	slog.Info("starting", "config", cfg)

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("create db pool: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping db: %w", err)
	}
	slog.Info("database connected")

	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() {
		if err := sqlDB.Close(); err != nil {
			slog.Error("close sql db", "error", err)
		}
	}()

	if err := db.RunMigrations(sqlDB); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	slog.Info("migrations applied")

	repo := repository.NewPostgresIncidentRepo(pool)
	svc := service.NewIncidentService(repo, cfg)

	mux := http.NewServeMux()

	health := handler.NewHealthHandler(pool)
	mux.HandleFunc("GET /health", health.Health)
	mux.HandleFunc("GET /ready", health.Ready)

	incidents := handler.NewIncidentHandler(svc)
	mux.HandleFunc("POST /api/v1/incidents", incidents.Create)
	mux.HandleFunc("GET /api/v1/incidents/{id}", incidents.Get)
	mux.HandleFunc("GET /api/v1/incidents", incidents.List)
	mux.HandleFunc("POST /api/v1/incidents/{id}/retry", incidents.Retry)

	srv := &http.Server{
		Addr: cfg.Addr,
		Handler: middleware.Chain(mux,
			middleware.Recovery,
			middleware.RequestID,
			middleware.AccessLog,
			middleware.BodyLimit,
		),
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server error", "error", err)
		}
	}()

	slog.Info("server started", "addr", cfg.Addr)

	<-ctx.Done()
	slog.Info("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("server shutdown: %w", err)
	}

	return nil
}
