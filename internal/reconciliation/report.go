// Package reconciliation produces monthly cost reports per plan §19.
//
// One row per (report_month, provider, model). Plate-side totals are summed
// from ai_usage_events with the §19.1 filter:
//
//	payer          = 'plate_managed'
//	usage_source   = 'provider_usage'   (excludes backfilled and estimated)
//	pricing_status = 'priced'           (excludes priced_zero and missing_pricing)
//
// Provider invoice amounts come in via CSV (one column per provider/model row).
// Variance is signed relative to the invoice — negative means Plate's ledger
// is LOWER than the invoice (events lost or under-attributed); positive means
// HIGHER (pricing drift, retry double-counting). variance_status flags
// anything whose magnitude exceeds the configured threshold for investigation.
package reconciliation

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Status values mirror the cost_reconciliation_reports CHECK constraint.
const (
	StatusOK              = "ok"
	StatusInvestigate     = "investigate"
	StatusPendingInvoice  = "pending_invoice"
)

// Default variance threshold per plan §19.2.
const DefaultVarianceThresholdPct = 5.0

// PlateRollup is the (provider, model) total summed from ai_usage_events
// over the report month using the §19.1 filter.
type PlateRollup struct {
	Provider string
	Model    string
	TotalUSD float64
	EventCount int64
}

// Invoice is one provider-supplied amount for a (provider, model). Sourced
// from the CSV the operator imports.
type Invoice struct {
	Provider  string
	Model     string
	AmountUSD float64
}

// ReportRow is what we write to cost_reconciliation_reports.
type ReportRow struct {
	ReportMonth      time.Time   // first day of the month, UTC
	Provider         string
	Model            string
	PlateTotalUSD    float64
	ProviderInvoice  *float64    // nil when no invoice was supplied
	VariancePct      *float64    // nil when invoice is nil
	VarianceStatus   string
	EventCount       int64
}

// ParseMonth converts a YYYY-MM string into the first instant of that month UTC.
// Used as report_month and as the lower bound of the SUM window.
func ParseMonth(s string) (time.Time, error) {
	t, err := time.Parse("2006-01", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid month %q (expected YYYY-MM): %w", s, err)
	}
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC), nil
}

// NextMonth returns the first instant of the month immediately after t (UTC).
// Used as the upper bound (exclusive) of the SUM window.
func NextMonth(t time.Time) time.Time {
	t = t.UTC()
	year, month := t.Year(), t.Month()
	if month == time.December {
		return time.Date(year+1, time.January, 1, 0, 0, 0, 0, time.UTC)
	}
	return time.Date(year, month+1, 1, 0, 0, 0, 0, time.UTC)
}

// VarianceResult is what the Compute function returns per (provider, model)
// pair. Callers assemble it into a ReportRow before persisting.
type VarianceResult struct {
	PlateTotalUSD   float64
	ProviderInvoice *float64
	VariancePct     *float64
	Status          string
}

// Compute returns the variance + status for one (provider, model).
//
// Rules:
//
//   - invoice == nil → status='pending_invoice', variance=nil
//   - invoice != nil → variance_pct = (plate - invoice) / max(|invoice|, $0.01) × 100
//     status is 'ok' if |variance_pct| ≤ threshold, 'investigate' otherwise.
//
// The $0.01 floor on the denominator keeps the math sensible when an
// invoice came in at $0 but Plate's ledger isn't (a real signal that
// something landed where it shouldn't have).
func Compute(plate float64, invoice *float64, thresholdPct float64) VarianceResult {
	if invoice == nil {
		return VarianceResult{
			PlateTotalUSD:   plate,
			ProviderInvoice: nil,
			VariancePct:     nil,
			Status:          StatusPendingInvoice,
		}
	}
	inv := *invoice
	denom := math.Abs(inv)
	if denom < 0.01 {
		denom = 0.01
	}
	pct := (plate - inv) / denom * 100.0
	status := StatusOK
	if math.Abs(pct) > thresholdPct {
		status = StatusInvestigate
	}
	return VarianceResult{
		PlateTotalUSD:   plate,
		ProviderInvoice: invoice,
		VariancePct:     &pct,
		Status:          status,
	}
}

// BuildRows assembles ReportRow entries from rollups + invoices for a single
// report month. Each rollup gets one row; the invoice is matched by
// (provider, model). Returns an error if any input has empty provider/model.
func BuildRows(reportMonth time.Time, rollups []PlateRollup, invoices []Invoice, thresholdPct float64) ([]ReportRow, error) {
	if reportMonth.IsZero() {
		return nil, errors.New("reportMonth is zero")
	}
	if thresholdPct < 0 {
		return nil, errors.New("thresholdPct must be non-negative")
	}

	invIdx := map[string]float64{}
	for _, iv := range invoices {
		if iv.Provider == "" || iv.Model == "" {
			return nil, fmt.Errorf("invoice row has empty provider or model: %+v", iv)
		}
		invIdx[invoiceKey(iv.Provider, iv.Model)] = iv.AmountUSD
	}

	out := make([]ReportRow, 0, len(rollups))
	for _, r := range rollups {
		if r.Provider == "" || r.Model == "" {
			return nil, fmt.Errorf("rollup has empty provider or model: %+v", r)
		}
		var invoicePtr *float64
		if v, ok := invIdx[invoiceKey(r.Provider, r.Model)]; ok {
			invoicePtr = &v
		}
		result := Compute(r.TotalUSD, invoicePtr, thresholdPct)
		out = append(out, ReportRow{
			ReportMonth:     reportMonth,
			Provider:        r.Provider,
			Model:           r.Model,
			PlateTotalUSD:   result.PlateTotalUSD,
			ProviderInvoice: result.ProviderInvoice,
			VariancePct:     result.VariancePct,
			VarianceStatus:  result.Status,
			EventCount:      r.EventCount,
		})
	}
	return out, nil
}

func invoiceKey(provider, model string) string {
	return provider + "\x00" + model
}
