package api

import (
	"context"
	"errors"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/plate-platform/cost-api/internal/adminstate"
)

type GetBackfillStatusOutput struct {
	Body struct {
		Key       string `json:"key"`
		Value     string `json:"value"`
		UpdatedAt string `json:"updated_at,omitempty"`
		UpdatedBy string `json:"updated_by,omitempty"`
	}
}

// handleGetBackfillStatus returns the current value of historical_backfill_status.
// Plan §17.4 — the global dashboard MFE polls this to control the launch banner.
func (s *Server) handleGetBackfillStatus(ctx context.Context, _ *struct{}) (*GetBackfillStatusOutput, error) {
	value, err := s.adminState.Get(ctx, adminstate.KeyHistoricalBackfillStatus)
	if err != nil && !errors.Is(err, adminstate.ErrUnknownKey) {
		return nil, huma.Error500InternalServerError("failed to read admin state", err)
	}

	out := &GetBackfillStatusOutput{}
	out.Body.Key = adminstate.KeyHistoricalBackfillStatus
	if errors.Is(err, adminstate.ErrUnknownKey) {
		// Should never happen — migration seeds it — but degrade gracefully.
		out.Body.Value = adminstate.BackfillStatusNotStarted
	} else {
		out.Body.Value = value
	}
	return out, nil
}

// ─── /admin/unpriced-events ──────────────────────────────────────────────
//
// Plan §17.3: ops-facing view of events that were captured with usage but no
// matching pricing row. After ops adds the pricing row, the recompute-pricing
// CLI (plan §11.5) backfills costs for these events.

type UnpricedEventsRow struct {
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	EventCount   int64  `json:"event_count"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

type GetUnpricedEventsInput struct {
	From string `query:"from" doc:"Start of window, RFC3339 UTC (default: now-30d)"`
	To   string `query:"to"   doc:"End of window, RFC3339 UTC (default: now)"`
}

type GetUnpricedEventsOutput struct {
	Body struct {
		From time.Time           `json:"from"`
		To   time.Time           `json:"to"`
		Rows []UnpricedEventsRow `json:"rows"`
	}
}

func (s *Server) handleUnpricedEvents(ctx context.Context, in *GetUnpricedEventsInput) (*GetUnpricedEventsOutput, error) {
	now := time.Now().UTC()
	from := now.Add(-30 * 24 * time.Hour)
	to := now
	if in.From != "" {
		t, err := time.Parse(time.RFC3339, in.From)
		if err != nil {
			return nil, huma.Error400BadRequest("invalid from: " + err.Error())
		}
		from = t.UTC()
	}
	if in.To != "" {
		t, err := time.Parse(time.RFC3339, in.To)
		if err != nil {
			return nil, huma.Error400BadRequest("invalid to: " + err.Error())
		}
		to = t.UTC()
	}
	if !from.Before(to) {
		return nil, huma.Error400BadRequest("from must be before to")
	}

	// Uses the partial index idx_ai_usage_events_pricing_status (migration 0001).
	const q = `
SELECT provider, model,
       COUNT(*)                       AS event_count,
       COALESCE(SUM(input_tokens),  0) AS input_tokens,
       COALESCE(SUM(output_tokens), 0) AS output_tokens
FROM ai_usage_events
WHERE pricing_status = 'missing_pricing'
  AND created_at >= $1 AND created_at < $2
GROUP BY provider, model
ORDER BY event_count DESC`

	rows, err := s.db.QueryxContext(ctx, q, from, to)
	if err != nil {
		return nil, huma.Error500InternalServerError("unpriced-events query failed", err)
	}
	defer rows.Close() //nolint:errcheck

	out := &GetUnpricedEventsOutput{}
	out.Body.From = from
	out.Body.To = to
	for rows.Next() {
		var r UnpricedEventsRow
		if err := rows.Scan(&r.Provider, &r.Model, &r.EventCount, &r.InputTokens, &r.OutputTokens); err != nil {
			return nil, huma.Error500InternalServerError("unpriced-events scan failed", err)
		}
		out.Body.Rows = append(out.Body.Rows, r)
	}
	return out, nil
}

// ─── /admin/metrics ──────────────────────────────────────────────────────
//
// Plan §5.3 cost_api_* counters. Snapshot of process-lifetime counters; reset
// on restart. Surfaced for ops/dashboard health checks.

type AdminMetricsOutput struct {
	Body struct {
		EventsReceived       int64 `json:"cost_api_events_received"`
		EventsRejected       int64 `json:"cost_api_events_rejected"`
		EventsMissingPricing int64 `json:"cost_api_events_missing_pricing"`
		Uptime               string `json:"uptime"`
	}
}

func (s *Server) handleAdminMetrics(_ context.Context, _ *struct{}) (*AdminMetricsOutput, error) {
	snap := s.metrics.snapshot()
	out := &AdminMetricsOutput{}
	out.Body.EventsReceived = snap.EventsReceived
	out.Body.EventsRejected = snap.EventsRejected
	out.Body.EventsMissingPricing = snap.EventsMissingPricing
	out.Body.Uptime = time.Since(s.metrics.startedAt).Truncate(time.Second).String()
	return out, nil
}

// ─── /admin/reconciliation ───────────────────────────────────────────────
//
// Plan §19 / Phase 6. Lists reconciliation report rows. Filtered by month range
// (inclusive at both ends, since each row's report_month is the first day of
// the covered month). Default window is the trailing 12 months.

type ReconciliationRow struct {
	ReportMonth        string   `json:"report_month"`            // YYYY-MM-DD (first of month)
	Provider           string   `json:"provider"`
	Model              string   `json:"model"`
	PlateTotalCostUSD  float64  `json:"plate_total_cost_usd"`
	ProviderInvoiceUSD *float64 `json:"provider_invoice_usd,omitempty"`
	VariancePct        *float64 `json:"variance_pct,omitempty"`
	VarianceStatus     string   `json:"variance_status"`
}

type GetReconciliationInput struct {
	FromMonth string `query:"from_month" doc:"Start month, YYYY-MM (default: now - 12 months)"`
	ToMonth   string `query:"to_month"   doc:"End month, YYYY-MM (default: current month)"`
	Status    string `query:"status"     doc:"Filter by variance_status (ok|investigate|pending_invoice)"`
}

type GetReconciliationOutput struct {
	Body struct {
		Rows  []ReconciliationRow `json:"rows"`
		Total int                 `json:"total"`
	}
}

func (s *Server) handleAdminReconciliation(ctx context.Context, in *GetReconciliationInput) (*GetReconciliationOutput, error) {
	now := time.Now().UTC()
	defaultFrom := time.Date(now.Year()-1, now.Month(), 1, 0, 0, 0, 0, time.UTC)
	defaultTo := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	from := defaultFrom
	to := defaultTo
	if in.FromMonth != "" {
		t, err := time.Parse("2006-01", in.FromMonth)
		if err != nil {
			return nil, huma.Error400BadRequest("invalid from_month (want YYYY-MM): " + err.Error())
		}
		from = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	if in.ToMonth != "" {
		t, err := time.Parse("2006-01", in.ToMonth)
		if err != nil {
			return nil, huma.Error400BadRequest("invalid to_month (want YYYY-MM): " + err.Error())
		}
		to = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	if from.After(to) {
		return nil, huma.Error400BadRequest("from_month must be ≤ to_month")
	}
	if in.Status != "" {
		switch in.Status {
		case "ok", "investigate", "pending_invoice":
		default:
			return nil, huma.Error400BadRequest("invalid status (allowed: ok, investigate, pending_invoice)")
		}
	}

	const q = `
SELECT report_month, provider, model,
       plate_total_cost_usd, provider_invoice_usd, variance_pct, variance_status
FROM   cost_reconciliation_reports
WHERE  report_month >= $1
  AND  report_month <= $2
  AND  ($3::text IS NULL OR variance_status = $3)
ORDER  BY report_month DESC, provider, model`

	var statusParam *string
	if in.Status != "" {
		statusParam = &in.Status
	}
	rows, err := s.db.QueryxContext(ctx, q, from, to, statusParam)
	if err != nil {
		return nil, huma.Error500InternalServerError("reconciliation query failed", err)
	}
	defer rows.Close() //nolint:errcheck

	out := &GetReconciliationOutput{}
	for rows.Next() {
		var (
			reportMonth time.Time
			r           ReconciliationRow
		)
		if err := rows.Scan(
			&reportMonth, &r.Provider, &r.Model,
			&r.PlateTotalCostUSD, &r.ProviderInvoiceUSD, &r.VariancePct, &r.VarianceStatus,
		); err != nil {
			return nil, huma.Error500InternalServerError("reconciliation scan failed", err)
		}
		r.ReportMonth = reportMonth.UTC().Format("2006-01-02")
		out.Body.Rows = append(out.Body.Rows, r)
	}
	out.Body.Total = len(out.Body.Rows)
	return out, nil
}
