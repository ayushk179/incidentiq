package db

import (
	"database/sql"
	"fmt"

	"github.com/ayushk179/incidentiq/migrations"
	"github.com/pressly/goose/v3"
)

func RunMigrations(db *sql.DB) error {
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("db: set dialect: %w", err)
	}
	if err := goose.Up(db, "."); err != nil {
		return fmt.Errorf("db: run migrations: %w", err)
	}
	return nil
}
