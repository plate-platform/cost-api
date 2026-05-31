// recompute-pricing — fills cost for events that were captured with usage
// but no matching pricing row at the time. Plan §11.5.
//
// Behavior:
//
//  1. Find events matching (--provider --model [--customer-id]) within
//     [--from --to] where pricing_status = 'missing_pricing'.
//  2. For each event, run the pricing lookup against the current rate card
//     (cost-api's ai_model_pricing) using the event's created_at.
//  3. If a row matches, recompute input/output/total cost via the same
//     calculator as the live POST /usage/events path, store pricing_row_id +
//     pricing_snapshot, and set pricing_status to 'priced' (or 'priced_zero'
//     if the result is exactly 0).
//  4. usage_source is NEVER modified — only pricing_status. Tokens came
//     from provider_usage in real time; only pricing was delayed.
//
// Idempotency: rerunning after a successful run flips no rows, because the
// WHERE clause filters by pricing_status='missing_pricing'. Safe to retry.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/plate-platform/cost-api/internal/calculator"
	"github.com/plate-platform/cost-api/internal/pricing"
	"github.com/plate-platform/cost-api/models"
)

func main() {
	costDSN := flag.String("cost-dsn", "", "cost-api Postgres DSN. Env: POSTGRES_DSN")
	provider := flag.String("provider", "", "Provider (anthropic|openai|google). Required.")
	model := flag.String("model", "", "Model identifier. Required.")
	customerID := flag.String("customer-id", "", "Optional customer scope; empty = default rate card only")
	fromStr := flag.String("from", "", "Window start (RFC3339, UTC). Default: oldest matching event")
	toStr := flag.String("to", "", "Window end (RFC3339, UTC). Default: now")
	dryRun := flag.Bool("dry-run", false, "Report what would change, don't update")
	batchSize := flag.Int("batch-size", 500, "Events updated per transaction")
	flag.Parse()

	if *costDSN == "" {
		if v := os.Getenv("POSTGRES_DSN"); v != "" {
			*costDSN = v
		} else {
			*costDSN = os.Getenv("DATABASE_URL")
		}
	}
	if *costDSN == "" || *provider == "" || *model == "" {
		fmt.Fprintln(os.Stderr, "FATAL: --cost-dsn (or POSTGRES_DSN), --provider, and --model are required")
		os.Exit(2)
	}

	var from, to time.Time
	now := time.Now().UTC()
	to = now
	if *fromStr != "" {
		t, err := time.Parse(time.RFC3339, *fromStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "FATAL: --from: %v\n", err)
			os.Exit(2)
		}
		from = t.UTC()
	}
	if *toStr != "" {
		t, err := time.Parse(time.RFC3339, *toStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "FATAL: --to: %v\n", err)
			os.Exit(2)
		}
		to = t.UTC()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stats, err := run(ctx, runOpts{
		costDSN:     *costDSN,
		provider:    *provider,
		model:       *model,
		customerID:  nullableString(*customerID),
		from:        from,
		to:          to,
		dryRun:      *dryRun,
		batchSize:   *batchSize,
	})
	printStats(stats, *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}
}

type runOpts struct {
	costDSN    string
	provider   string
	model      string
	customerID *string
	from       time.Time
	to         time.Time
	dryRun     bool
	batchSize  int
}

type runStats struct {
	scanned   int
	priced    int
	priced0   int
	stillMissing int
	totalRecoveredUSD float64
}

func run(ctx context.Context, o runOpts) (runStats, error) {
	var stats runStats

	db, err := sqlx.ConnectContext(ctx, "pgx", o.costDSN)
	if err != nil {
		return stats, fmt.Errorf("connect: %w", err)
	}
	defer db.Close() //nolint:errcheck

	pricingStore := pricing.New(db)

	// Stream the candidate events. `created_at` defaults to epoch when --from
	// is unset, which matches "all matching events ever".
	const selectQ = `
SELECT id, created_at, input_tokens, output_tokens
FROM   ai_usage_events
WHERE  pricing_status = 'missing_pricing'
  AND  provider = $1
  AND  model    = $2
  AND  ($3::text  IS NULL OR customer_id = $3)
  AND  created_at >= $4
  AND  created_at <  $5
ORDER  BY created_at`

	rows, err := db.QueryxContext(ctx, selectQ, o.provider, o.model, o.customerID, o.from, o.to)
	if err != nil {
		return stats, fmt.Errorf("scan candidates: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	type candidate struct {
		ID           string
		CreatedAt    time.Time
		InputTokens  int64
		OutputTokens int64
	}
	var batch []candidate
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		tx, err := db.BeginTxx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin tx: %w", err)
		}
		defer tx.Rollback() //nolint:errcheck

		for _, c := range batch {
			row, err := pricingStore.Lookup(ctx, o.provider, o.model, o.customerID, c.CreatedAt)
			if err != nil {
				if errors.Is(err, pricing.ErrNoMatch) {
					stats.stillMissing++
					continue
				}
				return fmt.Errorf("pricing lookup for event %s: %w", c.ID, err)
			}
			result, err := calculator.Compute(c.InputTokens, c.OutputTokens, row)
			if err != nil {
				return fmt.Errorf("compute event %s: %w", c.ID, err)
			}

			if !o.dryRun {
				if _, err := tx.ExecContext(ctx, `
UPDATE ai_usage_events
   SET input_cost_usd  = $1,
       output_cost_usd = $2,
       total_cost_usd  = $3,
       pricing_status  = $4,
       pricing_row_id  = $5,
       pricing_snapshot = $6
 WHERE id = $7`,
					result.InputCostUSD, result.OutputCostUSD, result.TotalCostUSD,
					result.PricingStatus, deref(result.PricingRowID),
					[]byte(result.PricingSnapshot), c.ID,
				); err != nil {
					return fmt.Errorf("update event %s: %w", c.ID, err)
				}
			}

			switch result.PricingStatus {
			case models.PricingStatusPriced:
				stats.priced++
				stats.totalRecoveredUSD += result.TotalCostUSD
			case models.PricingStatusPricedZero:
				stats.priced0++
			default:
				stats.stillMissing++
			}
		}
		if o.dryRun {
			return nil
		}
		return tx.Commit()
	}

	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.ID, &c.CreatedAt, &c.InputTokens, &c.OutputTokens); err != nil {
			return stats, fmt.Errorf("scan row: %w", err)
		}
		stats.scanned++
		batch = append(batch, c)
		if len(batch) >= o.batchSize {
			if err := flush(); err != nil {
				return stats, err
			}
			batch = batch[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}
	if err := flush(); err != nil {
		return stats, err
	}

	return stats, nil
}

func printStats(s runStats, dryRun bool) {
	fmt.Println("──── RECOMPUTE-PRICING SUMMARY ────")
	if dryRun {
		fmt.Println("mode             : dry-run")
	} else {
		fmt.Println("mode             : apply")
	}
	fmt.Printf("scanned          : %d\n", s.scanned)
	fmt.Printf("priced           : %d\n", s.priced)
	fmt.Printf("priced_zero      : %d\n", s.priced0)
	fmt.Printf("still missing    : %d (no matching pricing row in window)\n", s.stillMissing)
	fmt.Printf("cost recovered   : $%.6f\n", s.totalRecoveredUSD)
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) interface{} {
	if s == nil {
		return nil
	}
	// pricing_row_id is a uuid column; sqlx accepts a string.
	return *s
}

// Compile-time check that the calculator + pricing + models packages still
// expose what we need. Cheap insurance against future refactors.
var _ = sql.ErrNoRows
