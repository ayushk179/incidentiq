package config

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration loaded from environment variables.
type Config struct {
	Addr            string
	LogLevel        slog.Level
	DatabaseURL     string
	AllowedServices []string
	MaxWindow       time.Duration

	// Worker pool (investigation engine).
	WorkerConcurrency   int
	WorkerPollInterval  time.Duration
	WorkerLeaseDuration time.Duration
	WorkerShutdownGrace time.Duration
}

// Load reads configuration from the environment. It returns an error if any
// required variable is absent or any value is invalid.
func Load() (*Config, error) {
	cfg := &Config{}

	cfg.Addr = getEnv("HTTP_ADDR", ":8080")

	rawLevel := getEnv("LOG_LEVEL", "info")
	if err := cfg.LogLevel.UnmarshalText([]byte(rawLevel)); err != nil {
		return nil, fmt.Errorf("config: invalid LOG_LEVEL %q: %w", rawLevel, err)
	}

	var ok bool
	cfg.DatabaseURL, ok = os.LookupEnv("DATABASE_URL")
	if !ok {
		return nil, fmt.Errorf("config: DATABASE_URL is required")
	}

	raw := getEnv("ALLOWED_SERVICES", "order-service,payment-service,inventory-service")
	cfg.AllowedServices = strings.Split(raw, ",")

	rawWindow := getEnv("MAX_WINDOW", "1h")
	var err error
	cfg.MaxWindow, err = time.ParseDuration(rawWindow)
	if err != nil {
		return nil, fmt.Errorf("config: invalid MAX_WINDOW %q: %w", rawWindow, err)
	}

	rawConc := getEnv("WORKER_CONCURRENCY", "4")
	cfg.WorkerConcurrency, err = strconv.Atoi(rawConc)
	if err != nil || cfg.WorkerConcurrency < 1 {
		return nil, fmt.Errorf("config: WORKER_CONCURRENCY must be a positive integer, got %q", rawConc)
	}

	durations := []struct {
		key, def string
		dst      *time.Duration
	}{
		{"WORKER_POLL_INTERVAL", "1s", &cfg.WorkerPollInterval},
		{"WORKER_LEASE_DURATION", "2m", &cfg.WorkerLeaseDuration},
		{"WORKER_SHUTDOWN_GRACE", "20s", &cfg.WorkerShutdownGrace},
	}
	for _, d := range durations {
		raw := getEnv(d.key, d.def)
		v, err := time.ParseDuration(raw)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("config: %s must be a positive duration, got %q", d.key, raw)
		}
		*d.dst = v
	}

	return cfg, nil
}

// LogValue implements slog.LogValuer so that logging cfg never leaks secrets.
func (c *Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("addr", c.Addr),
		slog.String("log_level", c.LogLevel.String()),
		slog.String("database_url", "[redacted]"),
		slog.Any("allowed_services", c.AllowedServices),
		slog.Duration("max_window", c.MaxWindow),
		slog.Int("worker_concurrency", c.WorkerConcurrency),
		slog.Duration("worker_poll_interval", c.WorkerPollInterval),
		slog.Duration("worker_lease_duration", c.WorkerLeaseDuration),
		slog.Duration("worker_shutdown_grace", c.WorkerShutdownGrace),
	)
}

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}
