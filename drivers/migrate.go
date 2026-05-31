package drivers

import (
	"embed"
	"errors"
	"fmt"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// RunMigrations applies all pending schema migrations against the database at dsn.
// Idempotent: golang-migrate tracks applied versions, so calling on every boot is safe.
func RunMigrations(dsn string) error {
	src, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		return fmt.Errorf("drivers: load embedded migrations: %w", err)
	}

	migrateURL := dsn
	switch {
	case hasPrefix(dsn, "postgres://"):
		migrateURL = "pgx5://" + dsn[len("postgres://"):]
	case hasPrefix(dsn, "postgresql://"):
		migrateURL = "pgx5://" + dsn[len("postgresql://"):]
	}

	m, err := migrate.NewWithSourceInstance("iofs", src, migrateURL)
	if err != nil {
		return fmt.Errorf("drivers: init migrator: %w", err)
	}
	defer m.Close()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("drivers: apply migrations: %w", err)
	}
	return nil
}

func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// keep pgx migrate driver linked (init side effect only)
var _ = pgx.Postgres{}
