// Package pricing handles pricing-row lookup, customer_id precedence, and
// race-safe overlap checking when admins add new rate-card rows.
// See plan §9.3, §9.4 and the §9.3 advisory-lock pattern.
package pricing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/plate-platform/cost-api/models"
)

// ErrNoMatch is returned by Lookup when no pricing row matches.
// Callers must record the event with pricing_status='missing_pricing', cost=0.
var ErrNoMatch = errors.New("pricing: no matching row")

// ErrOverlap is returned by Create when an overlapping row exists for the same
// (provider, model, customer_id) time window.
var ErrOverlap = errors.New("pricing: overlapping effective window")

// Store wraps the sqlx DB handle.
type Store struct {
	DB *sqlx.DB
}

func New(db *sqlx.DB) *Store {
	return &Store{DB: db}
}

// Lookup picks the pricing row that applies to an event with the given
// provider/model/customer_id active at eventAt. Per plan §9.4:
//
//  1. Match provider + model.
//  2. Prefer customer-specific row when customer_id is non-nil.
//  3. Otherwise the default row (customer_id IS NULL).
//  4. effective_from <= eventAt AND (effective_to IS NULL OR eventAt < effective_to).
//
// Returns ErrNoMatch if no row applies.
func (s *Store) Lookup(ctx context.Context, provider, model string, customerID *string, eventAt time.Time) (*models.PricingRow, error) {
	// Prefer customer-specific row when customer_id is set.
	if customerID != nil && *customerID != "" {
		row, err := s.lookupOne(ctx, provider, model, customerID, eventAt)
		if err == nil {
			return row, nil
		}
		if !errors.Is(err, ErrNoMatch) {
			return nil, err
		}
		// Fall through to default rate card.
	}
	return s.lookupOne(ctx, provider, model, nil, eventAt)
}

func (s *Store) lookupOne(ctx context.Context, provider, model string, customerID *string, eventAt time.Time) (*models.PricingRow, error) {
	var row models.PricingRow
	var err error
	if customerID == nil {
		err = s.DB.GetContext(ctx, &row, `
SELECT id, provider, model, customer_id,
       input_price_per_1m_tokens, output_price_per_1m_tokens,
       currency, effective_from, effective_to, created_at
FROM   ai_model_pricing
WHERE  provider = $1
  AND  model    = $2
  AND  customer_id IS NULL
  AND  effective_from <= $3
  AND  (effective_to IS NULL OR $3 < effective_to)
ORDER BY effective_from DESC
LIMIT 1`, provider, model, eventAt)
	} else {
		err = s.DB.GetContext(ctx, &row, `
SELECT id, provider, model, customer_id,
       input_price_per_1m_tokens, output_price_per_1m_tokens,
       currency, effective_from, effective_to, created_at
FROM   ai_model_pricing
WHERE  provider = $1
  AND  model    = $2
  AND  customer_id = $3
  AND  effective_from <= $4
  AND  (effective_to IS NULL OR $4 < effective_to)
ORDER BY effective_from DESC
LIMIT 1`, provider, model, *customerID, eventAt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoMatch
	}
	if err != nil {
		return nil, fmt.Errorf("pricing: lookup: %w", err)
	}
	return &row, nil
}

// Create inserts a new pricing row, guarded by a Postgres advisory lock keyed on
// (provider, model, customer_id) so concurrent inserts can't both pass the
// overlap check. Returns ErrOverlap if an existing row's [effective_from,
// effective_to) overlaps the new row's window. Plan §9.3 race-safety rule.
func (s *Store) Create(ctx context.Context, row *models.PricingRow) error {
	if row.Currency == "" {
		row.Currency = "USD"
	}

	tx, err := s.DB.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pricing: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Advisory lock for the (provider, model, customer_id) tuple.
	lockKey := advisoryLockKey(row.Provider, row.Model, customerIDOrEmpty(row.CustomerID))
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
		return fmt.Errorf("pricing: advisory lock: %w", err)
	}

	// Overlap check.
	var overlapCount int
	if row.CustomerID == nil {
		err = tx.GetContext(ctx, &overlapCount, `
SELECT COUNT(*) FROM ai_model_pricing
WHERE provider = $1 AND model = $2 AND customer_id IS NULL
  AND tstzrange(effective_from, COALESCE(effective_to, 'infinity'::timestamptz), '[)')
   && tstzrange($3, COALESCE($4, 'infinity'::timestamptz), '[)')`,
			row.Provider, row.Model, row.EffectiveFrom, nullableTime(row.EffectiveTo))
	} else {
		err = tx.GetContext(ctx, &overlapCount, `
SELECT COUNT(*) FROM ai_model_pricing
WHERE provider = $1 AND model = $2 AND customer_id = $3
  AND tstzrange(effective_from, COALESCE(effective_to, 'infinity'::timestamptz), '[)')
   && tstzrange($4, COALESCE($5, 'infinity'::timestamptz), '[)')`,
			row.Provider, row.Model, *row.CustomerID, row.EffectiveFrom, nullableTime(row.EffectiveTo))
	}
	if err != nil {
		return fmt.Errorf("pricing: overlap check: %w", err)
	}
	if overlapCount > 0 {
		return ErrOverlap
	}

	// Insert.
	err = tx.QueryRowContext(ctx, `
INSERT INTO ai_model_pricing
  (provider, model, customer_id,
   input_price_per_1m_tokens, output_price_per_1m_tokens,
   currency, effective_from, effective_to)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, created_at`,
		row.Provider, row.Model, row.CustomerID,
		row.InputPricePer1MTokens, row.OutputPricePer1MTokens,
		row.Currency, row.EffectiveFrom, nullableTime(row.EffectiveTo),
	).Scan(&row.ID, &row.CreatedAt)
	if err != nil {
		return fmt.Errorf("pricing: insert: %w", err)
	}

	return tx.Commit()
}

// advisoryLockKey hashes the tuple into a bigint suitable for pg_advisory_xact_lock.
// FNV-64 is fine — collisions just serialize unrelated tuples, never lose data.
func advisoryLockKey(provider, model, customerID string) int64 {
	h := fnv.New64a()
	h.Write([]byte("pricing:"))
	h.Write([]byte(provider))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write([]byte(customerID))
	// pg advisory locks take signed bigint; reinterpret unsigned hash as int64.
	return int64(h.Sum64()) //nolint:gosec
}

func customerIDOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func nullableTime(nt sql.NullTime) interface{} {
	if !nt.Valid {
		return nil
	}
	return nt.Time
}
