package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/ayushk179/incidentiq/internal/alert"
	"github.com/ayushk179/incidentiq/internal/config"
	"github.com/ayushk179/incidentiq/internal/db"
	"github.com/ayushk179/incidentiq/internal/handler"
	"github.com/ayushk179/incidentiq/internal/investigation"
	"github.com/ayushk179/incidentiq/internal/llm/gemini"
	"github.com/ayushk179/incidentiq/internal/loki"
	"github.com/ayushk179/incidentiq/internal/metrics"
	"github.com/ayushk179/incidentiq/internal/middleware"
	"github.com/ayushk179/incidentiq/internal/repository"
	"github.com/ayushk179/incidentiq/internal/service"
	"github.com/ayushk179/incidentiq/internal/worker"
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

	app, err := newApp(cfg, pool, logger)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.Addr, Handler: app.handler, ReadHeaderTimeout: 10 * time.Second}

	// serverErr carries a fatal HTTP server error (e.g. port already in use)
	// back to run(), so the process exits instead of idling without a server.
	serverErr := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- fmt.Errorf("http server: %w", err)
		}
	}()
	slog.Info("server started", "addr", cfg.Addr)

	// Metrics on their own listener: scraped from inside the network,
	// never exposed with the public API, so they need no API key.
	var metricsSrv *http.Server
	if cfg.MetricsAddr != "" {
		mm := http.NewServeMux()
		mm.Handle("GET /metrics", app.metrics)
		metricsSrv = &http.Server{Addr: cfg.MetricsAddr, Handler: mm, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErr <- fmt.Errorf("metrics server: %w", err)
			}
		}()
		slog.Info("metrics server started", "addr", cfg.MetricsAddr)
	}

	// Background components get their own cancellable context so they can
	// also be stopped when the server fails, not only on a signal.
	bgCtx, stopBackground := context.WithCancel(ctx)
	defer stopBackground()
	waitBackground := app.runBackground(bgCtx)

	var runErr error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case runErr = <-serverErr:
		slog.Error("shutting down after server error", "error", runErr)
	}

	// Stop intake first (no new incidents), then drain the workers.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("server shutdown: %w", err))
	}
	if metricsSrv != nil {
		_ = metricsSrv.Shutdown(shutdownCtx) // nothing to drain
	}

	stopBackground()
	waitBackground() // bounded by WORKER_SHUTDOWN_GRACE

	return runErr
}

const alertWebhookPath = "/api/v1/alerts/grafana"

// app is the wired service: HTTP handler, worker pool and reaper. run()
// owns the process concerns around it (config, database, migrations,
// signals, the listening server); tests build the same app with newApp, so
// they exercise the production wiring rather than a copy of it.
type app struct {
	handler http.Handler
	metrics http.Handler // served on METRICS_ADDR
	workers *worker.Pool
	reaper  *worker.Reaper
}

// newApp wires every component by constructor injection.
func newApp(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) (*app, error) {
	repo := repository.NewPostgresIncidentRepo(pool)
	svc := service.NewIncidentService(repo, cfg)
	m := metrics.New()
	m.RegisterQueue(func(ctx context.Context) (metrics.QueueStats, error) {
		qs, err := repo.QueueState(ctx)
		return metrics.QueueStats{Pending: qs.Pending, InProgress: qs.InProgress, OldestDue: qs.OldestDue}, err
	})

	mux := http.NewServeMux()

	health := handler.NewHealthHandler(pool)
	mux.HandleFunc("GET /health", health.Health)
	mux.HandleFunc("GET /ready", health.Ready)

	// Everything under /api/ is authenticated by default: routes live on
	// their own mux, mounted behind RequireAPIKey, so a new route cannot
	// be left open by forgetting to wrap it. The alert webhook (below) is
	// the one exception, registered on the outer mux with a more specific
	// pattern; it authenticates with its own HMAC signature.
	api := http.NewServeMux()
	incidents := handler.NewIncidentHandler(svc)
	api.HandleFunc("POST /api/v1/incidents", incidents.Create)
	api.HandleFunc("GET /api/v1/incidents/{id}", incidents.Get)
	api.HandleFunc("GET /api/v1/incidents", incidents.List)
	api.HandleFunc("POST /api/v1/incidents/{id}/retry", incidents.Retry)
	api.HandleFunc("GET /api/v1/incidents/{id}/report", incidents.Report)
	if cfg.APIAuthDisabled {
		logger.Warn("API authentication is disabled (API_AUTH_DISABLED=true): anyone who can reach the API can use it")
		mux.Handle("/api/", api)
	} else {
		mux.Handle("/api/", middleware.RequireAPIKey(cfg.APIKeys)(api))
	}

	// The alert webhook exists only with a secret: without one there is no
	// way to tell Grafana from anyone else, and unsigned alerts would let
	// any caller spend LLM quota. Absent, the route is a plain 404.
	if cfg.GrafanaWebhookSecret != "" {
		alerts := handler.NewAlertHandler(svc, alert.Verifier{
			Secret:  []byte(cfg.GrafanaWebhookSecret),
			MaxSkew: cfg.GrafanaWebhookMaxSkew,
		}, cfg.GrafanaWebhookSignatureHeader, cfg.GrafanaWebhookTimestampHeader, m)
		mux.HandleFunc("POST "+alertWebhookPath, alerts.Grafana)
	}

	// Investigation pipeline: Loki client -> fetcher -> correlator ->
	// context builder (redaction, budget, prompt) -> provider.
	lokiClient := loki.New(loki.Config{
		BaseURL:    cfg.LokiURL,
		Timeout:    cfg.LokiTimeout,
		MaxRetries: cfg.LokiMaxRetries,
		PageSize:   cfg.LokiPageSize,
		MaxLines:   cfg.LokiMaxLines,
	}, &http.Client{Transport: m.LokiTransport(http.DefaultTransport)})
	callGraph := investigation.CallGraph(cfg.ServiceDependencies)
	provider, err := newProvider(cfg, callGraph, logger)
	if err != nil {
		return nil, err
	}
	processor := investigation.NewProcessor(
		investigation.NewFetcher(lokiClient, investigation.FetchConfig{
			Concurrency:    cfg.FetchConcurrency,
			TopN:           cfg.DiscoveryTopN,
			BaselineWindow: cfg.BaselineWindow,
		}),
		investigation.NewCorrelator(callGraph, investigation.DefaultSkewTolerance),
		investigation.NewContextBuilder(investigation.ContextConfig{
			MaxEvidenceChars: cfg.LLMMaxEvidenceChars,
			MaxLineChars:     cfg.LLMMaxLineChars,
		}, callGraph),
		provider,
		logger,
	).WithObserver(m)

	// The route label: ask the muxes which pattern serves the request.
	// "/api/" is the authenticated sub-router; the real pattern is inside.
	route := func(r *http.Request) string {
		_, p := mux.Handler(r)
		if p == "/api/" {
			_, p = api.Handler(r)
		}
		if p == "" {
			return "unmatched"
		}
		return p
	}

	return &app{
		metrics: m.Handler(),
		handler: middleware.Chain(mux,
			m.HTTP(route), // outermost: sees the 500 that Recovery writes after a panic
			middleware.Recovery,
			middleware.RequestID,
			middleware.AccessLog,
			middleware.BodyLimitExcept(alertWebhookPath), // it enforces handler.MaxAlertBody itself
		),
		workers: worker.NewPool(repo, processor, worker.Config{
			Concurrency:   cfg.WorkerConcurrency,
			PollInterval:  cfg.WorkerPollInterval,
			JobTimeout:    cfg.WorkerJobTimeout,
			MaxAttempts:   cfg.WorkerMaxAttempts,
			ShutdownGrace: cfg.WorkerShutdownGrace,
			Owner:         leaseOwner(),
			Observer:      m,
		}, logger),
		reaper: worker.NewReaper(repo, cfg.ReaperInterval, cfg.WorkerMaxAttempts, logger),
	}, nil
}

// runBackground starts the worker pool and the reaper. They stop when ctx
// ends; the returned func waits until they have (bounded by
// WORKER_SHUTDOWN_GRACE).
func (a *app) runBackground(ctx context.Context) (wait func()) {
	var bg sync.WaitGroup
	bg.Go(func() { a.workers.Run(ctx) })
	bg.Go(func() { a.reaper.Run(ctx) })
	return bg.Wait
}

// leaseOwner identifies this process in lease_owner: the hostname for humans
// (in Docker it is the container ID), plus a random suffix so two processes
// on one host are still distinguishable.
func leaseOwner() string {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return host + "-" + uuid.NewString()[:8]
}

// newProvider picks the LLM provider named by LLM_PROVIDER (validated by
// config.Load). The mock needs nothing; gemini needs its key.
func newProvider(cfg *config.Config, graph investigation.CallGraph, logger *slog.Logger) (investigation.Provider, error) {
	switch cfg.LLMProvider {
	case "gemini":
		p, err := gemini.New(gemini.Config{
			BaseURL:         cfg.GeminiBaseURL,
			APIKey:          cfg.GeminiAPIKey,
			Model:           cfg.LLMModel,
			Timeout:         cfg.LLMTimeout,
			MaxRetries:      cfg.LLMMaxRetries,
			RPM:             cfg.LLMRPM,
			MaxOutputTokens: cfg.LLMMaxOutputTokens,
			Logger:          logger,
		}, nil)
		if err != nil {
			return nil, fmt.Errorf("llm provider: %w", err)
		}
		return p, nil
	default:
		return investigation.NewMockProvider(graph), nil
	}
}
