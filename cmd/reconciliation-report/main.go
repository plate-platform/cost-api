// reconciliation-report — monthly Plate-vs-invoice variance reporter.
//
// Plan §19 / Phase 6.
//
// For a given report month YYYY-MM:
//
//  1. SUM(total_cost_usd) per (provider, model) from ai_usage_events with
//     the §19.1 filter (plate_managed + provider_usage + priced).
//  2. Optionally match each (provider, model) against a CSV of provider
//     invoice amounts.
//  3. Compute variance vs. the configured threshold (default 5%).
//  4. UPSERT one row per (report_month, provider, model) into
//     cost_reconciliation_reports.
//
// CSV format (comma-separated, header row required):
//
//	provider,model,amount_usd
//	anthropic,claude-sonnet-4-6,1234.56
//	openai,gpt-4-turbo,789.10
//
// Idempotency: re-running for the same month UPSERTs by (report_month,
// provider, model). Safe to re-import an updated CSV.
package main

import (
	"context"
	"encoding/csv"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/plate-platform/cost-api/internal/reconciliation"
)

func main() {
	costDSN := flag.String("cost-dsn", "", "cost-api Postgres DSN. Env: POSTGRES_DSN")
	monthStr := flag.String("month", "", "Report month, YYYY-MM. Required.")
	invoicesPath := flag.String("invoices", "", "Optional CSV: provider,model,amount_usd. Unmatched rollups land as 'pending_invoice'.")
	thresholdPct := flag.Float64("variance-threshold", reconciliation.DefaultVarianceThresholdPct, "Absolute variance % above which a row becomes 'investigate'")
	dryRun := flag.Bool("dry-run", false, "Print summary, do not write to cost_reconciliation_reports")
	flag.Parse()

	if *costDSN == "" {
		if v := os.Getenv("POSTGRES_DSN"); v != "" {
			*costDSN = v
		} else {
			*costDSN = os.Getenv("DATABASE_URL")
		}
	}
	if *costDSN == "" || *monthStr == "" {
		fmt.Fprintln(os.Stderr, "FATAL: --cost-dsn (or POSTGRES_DSN) and --month are required")
		os.Exit(2)
	}

	month, err := reconciliation.ParseMonth(*monthStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(2)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := run(ctx, runOpts{
		costDSN:      *costDSN,
		month:        month,
		invoicesPath: *invoicesPath,
		thresholdPct: *thresholdPct,
		dryRun:       *dryRun,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}
}

type runOpts struct {
	costDSN      string
	month        time.Time
	invoicesPath string
	thresholdPct float64
	dryRun       bool
}

func run(ctx context.Context, o runOpts) error {
	db, err := sqlx.ConnectContext(ctx, "pgx", o.costDSN)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer db.Close() //nolint:errcheck

	from := o.month
	to := reconciliation.NextMonth(o.month)

	rollups, err := loadRollups(ctx, db, from, to)
	if err != nil {
		return fmt.Errorf("load rollups: %w", err)
	}

	invoices := []reconciliation.Invoice{}
	if o.invoicesPath != "" {
		invoices, err = loadInvoices(o.invoicesPath)
		if err != nil {
			return fmt.Errorf("load invoices: %w", err)
		}
	}

	rows, err := reconciliation.BuildRows(o.month, rollups, invoices, o.thresholdPct)
	if err != nil {
		return fmt.Errorf("build rows: %w", err)
	}

	printSummary(o, rows)

	if o.dryRun {
		fmt.Println("\nDry run — no writes.")
		return nil
	}
	return upsertReports(ctx, db, rows)
}

// loadRollups computes per-(provider, model) totals for [from, to) using the
// §19.1 filter. Excludes backfilled rows and missing-pricing rows so the
// number compared to the provider invoice is the live, validated one.
func loadRollups(ctx context.Context, db *sqlx.DB, from, to time.Time) ([]reconciliation.PlateRollup, error) {
	const q = `
SELECT provider,
       model,
       COALESCE(SUM(total_cost_usd), 0) AS total_usd,
       COUNT(*)                          AS event_count
FROM   ai_usage_events
WHERE  created_at >= $1
  AND  created_at <  $2
  AND  payer          = 'plate_managed'
  AND  usage_source   = 'provider_usage'
  AND  pricing_status = 'priced'
GROUP  BY provider, model
ORDER  BY provider, model`

	rows, err := db.QueryxContext(ctx, q, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var out []reconciliation.PlateRollup
	for rows.Next() {
		var r reconciliation.PlateRollup
		if err := rows.Scan(&r.Provider, &r.Model, &r.TotalUSD, &r.EventCount); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// loadInvoices parses the CSV. Expects header row: provider,model,amount_usd.
// Skips rows with empty provider/model and rejects negative amounts.
func loadInvoices(path string) ([]reconciliation.Invoice, error) {
	f, err := os.Open(path) //nolint:gosec
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck

	r := csv.NewReader(f)
	r.TrimLeadingSpace = true

	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("read header: %w", err)
	}
	idx := map[string]int{}
	for i, name := range header {
		idx[strings.ToLower(strings.TrimSpace(name))] = i
	}
	req := []string{"provider", "model", "amount_usd"}
	for _, name := range req {
		if _, ok := idx[name]; !ok {
			return nil, fmt.Errorf("missing required column %q in CSV header", name)
		}
	}

	var out []reconciliation.Invoice
	lineNum := 1
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		lineNum++
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNum, err)
		}
		provider := strings.TrimSpace(rec[idx["provider"]])
		model := strings.TrimSpace(rec[idx["model"]])
		amountStr := strings.TrimSpace(rec[idx["amount_usd"]])
		if provider == "" || model == "" {
			// Silently skip blank rows so operators can leave gaps in their CSV.
			continue
		}
		amount, err := strconv.ParseFloat(amountStr, 64)
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid amount_usd %q: %w", lineNum, amountStr, err)
		}
		if amount < 0 {
			return nil, fmt.Errorf("line %d: amount_usd cannot be negative: %v", lineNum, amount)
		}
		out = append(out, reconciliation.Invoice{Provider: provider, Model: model, AmountUSD: amount})
	}
	return out, nil
}

func upsertReports(ctx context.Context, db *sqlx.DB, rows []reconciliation.ReportRow) error {
	if len(rows) == 0 {
		fmt.Println("Nothing to write — no rollups in the report window.")
		return nil
	}

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	const q = `
INSERT INTO cost_reconciliation_reports
  (report_month, provider, model,
   plate_total_cost_usd, provider_invoice_usd, variance_pct, variance_status,
   details)
VALUES
  ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (report_month, provider, model) DO UPDATE
   SET plate_total_cost_usd = EXCLUDED.plate_total_cost_usd,
       provider_invoice_usd = EXCLUDED.provider_invoice_usd,
       variance_pct         = EXCLUDED.variance_pct,
       variance_status      = EXCLUDED.variance_status,
       details              = EXCLUDED.details`

	for _, r := range rows {
		details := fmt.Sprintf(`{"event_count":%d}`, r.EventCount)
		if _, err := tx.ExecContext(ctx, q,
			r.ReportMonth, r.Provider, r.Model,
			r.PlateTotalUSD, r.ProviderInvoice, r.VariancePct, r.VarianceStatus,
			[]byte(details),
		); err != nil {
			return fmt.Errorf("upsert %s/%s: %w", r.Provider, r.Model, err)
		}
	}
	return tx.Commit()
}

func printSummary(o runOpts, rows []reconciliation.ReportRow) {
	fmt.Println("──── RECONCILIATION SUMMARY ────")
	fmt.Printf("report_month       : %s\n", o.month.Format("2006-01"))
	fmt.Printf("variance threshold : ±%.2f%%\n", o.thresholdPct)
	if o.invoicesPath == "" {
		fmt.Println("invoices source    : (none — all rows will land as pending_invoice)")
	} else {
		fmt.Printf("invoices source    : %s\n", o.invoicesPath)
	}
	if o.dryRun {
		fmt.Println("mode               : dry-run")
	} else {
		fmt.Println("mode               : apply")
	}

	if len(rows) == 0 {
		fmt.Println("\nNo rollups in window (filter: plate_managed + provider_usage + priced).")
		return
	}

	fmt.Println()
	fmt.Printf("%-12s %-30s %14s %14s %10s %s\n",
		"provider", "model", "plate_total", "invoice", "variance%", "status")
	for _, r := range rows {
		invStr := "(none)"
		if r.ProviderInvoice != nil {
			invStr = fmt.Sprintf("$%.2f", *r.ProviderInvoice)
		}
		varStr := "—"
		if r.VariancePct != nil {
			varStr = fmt.Sprintf("%+.2f%%", *r.VariancePct)
		}
		fmt.Printf("%-12s %-30s $%13.2f %14s %10s %s\n",
			r.Provider, r.Model, r.PlateTotalUSD, invStr, varStr, r.VarianceStatus)
	}

	// Count by status so operators see the headline at a glance.
	var ok, inv, pending int
	for _, r := range rows {
		switch r.VarianceStatus {
		case reconciliation.StatusOK:
			ok++
		case reconciliation.StatusInvestigate:
			inv++
		case reconciliation.StatusPendingInvoice:
			pending++
		}
	}
	fmt.Printf("\nstatus counts      : ok=%d  investigate=%d  pending_invoice=%d\n", ok, inv, pending)
}
