// Phase 5 backfill — Assure → cost-api.
//
// Reads test_runs rows that already have token_usage recorded, maps each
// to a backfilled ai_usage_events row (plan §18), and inserts idempotently.
//
// Idempotency: event_id is UUIDv5(NS, "assure_legacy:{test_run_id}") so
// rerunning produces zero new inserts.
//
// State machine: on start, flips cost_admin_state.historical_backfill_status
// to 'in_progress'. On error, flips to 'failed'. On success, leaves it at
// 'in_progress' — the operator validates and then flips to 'complete'
// out-of-band (plan §17.4 / §21 Phase 5).
//
// Usage:
//
//	backfill-assure \
//	  --source-dsn=postgres://user:pass@host:5432/assure?sslmode=disable \
//	  --cost-dsn=postgres://user:pass@host:5432/cost?sslmode=disable \
//	  --environment=prod \
//	  --customer-id=acme \
//	  --dry-run
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/plate-platform/cost-api/internal/adminstate"
	"github.com/plate-platform/cost-api/internal/backfill"
)

func main() {
	sourceDSN := flag.String("source-dsn", "", "Source (Assure) Postgres DSN. Env: ASSURE_POSTGRES_DSN")
	costDSN := flag.String("cost-dsn", "", "Target (cost-api) Postgres DSN. Env: POSTGRES_DSN")
	env := flag.String("environment", "prod", "Environment tag for backfilled rows (dev|staging|prod|sandbox)")
	customerID := flag.String("customer-id", "", "Optional customer_id for backfilled rows (empty = NULL)")
	batchSize := flag.Int("batch-size", 500, "Rows fetched per source query batch")
	maxRows := flag.Int("max-rows", 0, "Stop after this many source rows (0 = no limit; useful for staging)")
	dryRun := flag.Bool("dry-run", false, "Count + map + print summary, but do not insert")
	flag.Parse()

	if *sourceDSN == "" {
		*sourceDSN = os.Getenv("ASSURE_POSTGRES_DSN")
	}
	if *costDSN == "" {
		if v := os.Getenv("POSTGRES_DSN"); v != "" {
			*costDSN = v
		} else {
			*costDSN = os.Getenv("DATABASE_URL")
		}
	}
	if *sourceDSN == "" || *costDSN == "" {
		fmt.Fprintln(os.Stderr, "FATAL: --source-dsn and --cost-dsn (or ASSURE_POSTGRES_DSN / POSTGRES_DSN) are required")
		os.Exit(2)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := run(ctx, runOpts{
		sourceDSN:  *sourceDSN,
		costDSN:    *costDSN,
		env:        *env,
		customerID: *customerID,
		batchSize:  *batchSize,
		maxRows:    *maxRows,
		dryRun:     *dryRun,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}
}

type runOpts struct {
	sourceDSN  string
	costDSN    string
	env        string
	customerID string
	batchSize  int
	maxRows    int
	dryRun     bool
}

func run(ctx context.Context, o runOpts) error {
	source, err := sqlx.ConnectContext(ctx, "pgx", o.sourceDSN)
	if err != nil {
		return fmt.Errorf("connect source (assure): %w", err)
	}
	defer source.Close() //nolint:errcheck

	target, err := sqlx.ConnectContext(ctx, "pgx", o.costDSN)
	if err != nil {
		return fmt.Errorf("connect target (cost-api): %w", err)
	}
	defer target.Close() //nolint:errcheck

	admin := adminstate.New(target)
	// State machine — plan §17.4. CLI never sets 'complete'.
	if !o.dryRun {
		if err := admin.Set(ctx, adminstate.KeyHistoricalBackfillStatus, adminstate.BackfillStatusInProgress, "backfill-assure"); err != nil {
			return fmt.Errorf("set admin state in_progress: %w", err)
		}
	}

	migrationAnchor := time.Now().UTC()
	cid := nullableString(o.customerID)

	stats, runErr := drain(ctx, source, target, drainOpts{
		env:             o.env,
		customerID:      cid,
		batchSize:       o.batchSize,
		maxRows:         o.maxRows,
		dryRun:          o.dryRun,
		migrationAnchor: migrationAnchor,
	})

	if runErr != nil {
		if !o.dryRun {
			_ = admin.Set(context.Background(), adminstate.KeyHistoricalBackfillStatus, adminstate.BackfillStatusFailed, "backfill-assure")
		}
		printStats(stats, o.dryRun, migrationAnchor)
		return runErr
	}

	printStats(stats, o.dryRun, migrationAnchor)

	if o.dryRun {
		fmt.Println("Dry run complete. Re-run without --dry-run to apply.")
	} else {
		fmt.Println("Backfill complete. historical_backfill_status remains 'in_progress'.")
		fmt.Println("After validation, flip it to 'complete' with:")
		fmt.Println(`  UPDATE cost_admin_state`)
		fmt.Println(`     SET value='complete', updated_by='<your-name>', updated_at=now()`)
		fmt.Println(`   WHERE key='historical_backfill_status';`)
	}
	return nil
}

type drainOpts struct {
	env             string
	customerID      *string
	batchSize       int
	maxRows         int
	dryRun          bool
	migrationAnchor time.Time
}

type drainStats struct {
	scanned   int
	skipped   int
	mapped    int
	inserted  int
	conflicts int
	errors    int
}

func drain(ctx context.Context, source, target *sqlx.DB, o drainOpts) (drainStats, error) {
	var stats drainStats

	const q = `
SELECT id, project_id, started_at, token_usage
FROM   test_runs
WHERE  token_usage IS NOT NULL
ORDER  BY started_at NULLS LAST, id
LIMIT  $1 OFFSET $2`

	insertSQL := buildInsertSQL()
	insertStmt, err := target.PreparexContext(ctx, insertSQL)
	if err != nil {
		return stats, fmt.Errorf("prepare insert: %w", err)
	}
	defer insertStmt.Close() //nolint:errcheck

	offset := 0
	for {
		rows, err := source.QueryxContext(ctx, q, o.batchSize, offset)
		if err != nil {
			return stats, fmt.Errorf("scan source batch (offset=%d): %w", offset, err)
		}

		batchCount := 0
		for rows.Next() {
			batchCount++
			stats.scanned++

			var (
				id         string
				projectID  sql.NullString
				startedAt  sql.NullTime
				tokenUsage []byte
			)
			if err := rows.Scan(&id, &projectID, &startedAt, &tokenUsage); err != nil {
				stats.errors++
				continue
			}

			run := assureRowToTestRun(id, projectID, startedAt, tokenUsage)
			ev, ok := backfill.MapAssureTestRun(run, backfill.AssureBackfillOptions{
				Environment:         o.env,
				CustomerID:          o.customerID,
				MigrationAnchorTime: o.migrationAnchor,
			})
			if !ok {
				stats.skipped++
				continue
			}
			stats.mapped++

			if o.dryRun {
				continue
			}

			res, err := insertStmt.ExecContext(ctx,
				ev.EventID, ev.SchemaVersion, ev.SourceSystem, ev.SourceEventID,
				ev.CreatedAt, ev.Environment, ev.ProjectID, ev.Component, ev.Submodule, ev.RunID,
				ev.Provider, ev.Model,
				ev.Payer, ev.CustomerID, ev.CredentialSource,
				ev.InputTokens, ev.OutputTokens, []byte(ev.ProviderUsageJSON),
				ev.InputCostUSD, ev.OutputCostUSD, ev.TotalCostUSD,
				ev.UsageSource, ev.PricingStatus,
				[]byte(ev.PricingSnapshotJSON),
				ev.Status, ev.RetentionAnchorAt,
			)
			if err != nil {
				stats.errors++
				fmt.Fprintf(os.Stderr, "insert error for source_event_id=%s: %v\n", ev.SourceEventID, err)
				continue
			}
			affected, _ := res.RowsAffected()
			if affected == 0 {
				stats.conflicts++
			} else {
				stats.inserted++
			}

			if o.maxRows > 0 && stats.scanned >= o.maxRows {
				rows.Close() //nolint:errcheck
				return stats, nil
			}
		}
		_ = rows.Close()

		if batchCount < o.batchSize {
			// drained
			return stats, nil
		}
		offset += o.batchSize

		// Tiny progress beacon every 5 batches.
		if offset%(o.batchSize*5) == 0 {
			fmt.Printf("  scanned=%d mapped=%d inserted=%d conflicts=%d errors=%d\n",
				stats.scanned, stats.mapped, stats.inserted, stats.conflicts, stats.errors)
		}
	}
}

func assureRowToTestRun(id string, projectID sql.NullString, startedAt sql.NullTime, tokenUsage []byte) backfill.AssureTestRun {
	out := backfill.AssureTestRun{ID: id}
	if projectID.Valid && projectID.String != "" {
		v := projectID.String
		out.ProjectID = &v
	}
	if startedAt.Valid {
		t := startedAt.Time
		out.StartedAt = &t
	}
	if len(tokenUsage) > 0 && string(tokenUsage) != "null" {
		var raw struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		}
		if err := json.Unmarshal(tokenUsage, &raw); err == nil {
			out.PromptTokens = raw.PromptTokens
			out.CompletionTokens = raw.CompletionTokens
			out.TotalTokens = raw.TotalTokens
		}
	}
	return out
}

func buildInsertSQL() string {
	return `
INSERT INTO ai_usage_events
  (event_id, schema_version, source_system, source_event_id,
   created_at, environment, project_id, component, submodule, run_id,
   provider, model,
   payer, customer_id, credential_source,
   input_tokens, output_tokens, provider_usage,
   input_cost_usd, output_cost_usd, total_cost_usd,
   usage_source, pricing_status,
   pricing_snapshot,
   status, retention_anchor_at)
VALUES
  ($1, $2, $3, $4,
   $5, $6, $7, $8, $9, $10,
   $11, $12,
   $13, $14, $15,
   $16, $17, $18,
   $19, $20, $21,
   $22, $23,
   $24,
   $25, $26)
ON CONFLICT (event_id) DO NOTHING`
}

func printStats(s drainStats, dryRun bool, anchor time.Time) {
	fmt.Println("──── BACKFILL SUMMARY ────")
	fmt.Printf("migration anchor : %s\n", anchor.Format(time.RFC3339))
	if dryRun {
		fmt.Println("mode             : dry-run")
	} else {
		fmt.Println("mode             : apply")
	}
	fmt.Printf("scanned          : %d\n", s.scanned)
	fmt.Printf("skipped (no usage): %d\n", s.skipped)
	fmt.Printf("mapped           : %d\n", s.mapped)
	if !dryRun {
		fmt.Printf("inserted         : %d\n", s.inserted)
		fmt.Printf("conflicts (dedup): %d\n", s.conflicts)
		fmt.Printf("errors           : %d\n", s.errors)
	}
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
