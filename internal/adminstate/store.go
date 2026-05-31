// Package adminstate provides typed access to the cost_admin_state KV table.
// Holds operational flags like historical_backfill_status (plan §9.8, §17.4).
package adminstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
)

const (
	KeyHistoricalBackfillStatus = "historical_backfill_status"

	BackfillStatusNotStarted = "not_started"
	BackfillStatusInProgress = "in_progress"
	BackfillStatusComplete   = "complete"
	BackfillStatusFailed     = "failed"
)

// ErrUnknownKey is returned by Get when no row exists for the given key.
var ErrUnknownKey = errors.New("adminstate: unknown key")

type Store struct {
	DB *sqlx.DB
}

func New(db *sqlx.DB) *Store {
	return &Store{DB: db}
}

// Get returns the value for key. Returns ErrUnknownKey if no row exists.
func (s *Store) Get(ctx context.Context, key string) (string, error) {
	var value string
	err := s.DB.GetContext(ctx, &value, `SELECT value FROM cost_admin_state WHERE key = $1`, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnknownKey
	}
	if err != nil {
		return "", fmt.Errorf("adminstate: get %q: %w", key, err)
	}
	return value, nil
}

// Set upserts the value for key. updatedBy is logged for auditability.
func (s *Store) Set(ctx context.Context, key, value, updatedBy string) error {
	_, err := s.DB.ExecContext(ctx, `
INSERT INTO cost_admin_state (key, value, updated_by, updated_at)
VALUES ($1, $2, $3, now())
ON CONFLICT (key) DO UPDATE
  SET value = EXCLUDED.value,
      updated_by = EXCLUDED.updated_by,
      updated_at = now()`, key, value, nullableString(updatedBy))
	if err != nil {
		return fmt.Errorf("adminstate: set %q: %w", key, err)
	}
	return nil
}

func nullableString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}
