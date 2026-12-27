package db

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ayushk179/incidentiq/migrations"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// RunMigrations applies the embedded migrations. Every replica runs it at
// startup, so a Postgres session-level advisory lock (goose's session
// locker) makes them take turns: the first applies what is missing, the
// others then find nothing to do. Without it, two replicas starting
// together both apply the same migration and one of them fails to start.
func RunMigrations(db *sql.DB) error {
	// Waiting replicas retry the lock every second, for up to 5 minutes
	// (goose's default is every 5 seconds, which slows every rollout).
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, 300))
	if err != nil {
		return fmt.Errorf("db: migration lock: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("db: migrations: %w", err)
	}
	if _, err := p.Up(context.Background()); err != nil {
		return fmt.Errorf("db: run migrations: %w", err)
	}
	return nil
}
