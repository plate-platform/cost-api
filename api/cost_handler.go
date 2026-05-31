// Cost read endpoints (plan §12, Phase 3).
//
//   GET /api/v1/cost/summary
//   GET /api/v1/cost/by-component
//   GET /api/v1/cost/by-model
//   GET /api/v1/cost/by-project
//   GET /api/v1/cost/runs/{run_id}
//
// All endpoints accept date-range and optional filters. All time bounds are UTC
// (plan §17 default range / TZ rule). cost-api is domain-authorization-naïve:
// per §16, source services authorize their callers BEFORE calling here.

package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/danielgtaylor/huma/v2"
)

// Common filter fields shared across endpoints. Date bounds default to "last
// 30 days" UTC; from > to is rejected with 400.
type costFilters struct {
	From        string `query:"from"        doc:"Start of window, RFC3339 UTC (default: now-30d)"`
	To          string `query:"to"          doc:"End of window, RFC3339 UTC (default: now)"`
	Environment string `query:"environment" doc:"Filter by environment (dev|staging|prod|sandbox)"`
	ProjectID   string `query:"project_id"  doc:"Filter by project_id"`
	Component   string `query:"component"   doc:"Filter by component (chat|assure|...)"`
	Payer       string `query:"payer"       doc:"Filter by payer (plate_managed|customer_byok)"`
}

func resolveFilters(f costFilters) (from, to time.Time, env, project, component, payer *string, err error) {
	now := time.Now().UTC()
	from = now.Add(-30 * 24 * time.Hour)
	to = now
	if f.From != "" {
		t, e := time.Parse(time.RFC3339, f.From)
		if e != nil {
			err = fmt.Errorf("invalid from: %w", e)
			return
		}
		from = t.UTC()
	}
	if f.To != "" {
		t, e := time.Parse(time.RFC3339, f.To)
		if e != nil {
			err = fmt.Errorf("invalid to: %w", e)
			return
		}
		to = t.UTC()
	}
	if !from.Before(to) {
		err = errors.New("from must be before to")
		return
	}
	env = nullableFilter(f.Environment)
	project = nullableFilter(f.ProjectID)
	component = nullableFilter(f.Component)
	payer = nullableFilter(f.Payer)
	return
}

func nullableFilter(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ─── /cost/summary ───────────────────────────────────────────────────────

type GetCostSummaryInput struct {
	costFilters
}

type CostSummary struct {
	From                     time.Time `json:"from"`
	To                       time.Time `json:"to"`
	TotalCostUSD             float64   `json:"total_cost_usd"`
	TotalInputTokens         int64     `json:"total_input_tokens"`
	TotalOutputTokens        int64     `json:"total_output_tokens"`
	EventCount               int64     `json:"event_count"`
	MissingPricingEventCount int64     `json:"missing_pricing_event_count"`
	PlateManagedCostUSD      float64   `json:"plate_managed_cost_usd"`
	CustomerByokCostUSD      float64   `json:"customer_byok_cost_usd"`
	PlateManagedEventCount   int64     `json:"plate_managed_event_count"`
	CustomerByokEventCount   int64     `json:"customer_byok_event_count"`
}

type GetCostSummaryOutput struct {
	Body CostSummary
}

func (s *Server) handleCostSummary(ctx context.Context, in *GetCostSummaryInput) (*GetCostSummaryOutput, error) {
	from, to, env, project, component, payer, err := resolveFilters(in.costFilters)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}

	var out CostSummary
	out.From = from
	out.To = to

	const q = `
SELECT
  COALESCE(SUM(total_cost_usd), 0)                                            AS total_cost_usd,
  COALESCE(SUM(input_tokens), 0)                                              AS total_input_tokens,
  COALESCE(SUM(output_tokens), 0)                                             AS total_output_tokens,
  COUNT(*)                                                                    AS event_count,
  COUNT(*) FILTER (WHERE pricing_status = 'missing_pricing')                  AS missing_pricing_event_count,
  COALESCE(SUM(total_cost_usd) FILTER (WHERE payer = 'plate_managed'), 0)     AS plate_managed_cost_usd,
  COALESCE(SUM(total_cost_usd) FILTER (WHERE payer = 'customer_byok'), 0)     AS customer_byok_cost_usd,
  COUNT(*) FILTER (WHERE payer = 'plate_managed')                             AS plate_managed_event_count,
  COUNT(*) FILTER (WHERE payer = 'customer_byok')                             AS customer_byok_event_count
FROM ai_usage_events
WHERE created_at >= $1 AND created_at < $2
  AND ($3::text IS NULL OR environment = $3)
  AND ($4::text IS NULL OR project_id  = $4)
  AND ($5::text IS NULL OR component   = $5)
  AND ($6::text IS NULL OR payer       = $6)`

	err = s.db.QueryRowxContext(ctx, q, from, to, env, project, component, payer).Scan(
		&out.TotalCostUSD,
		&out.TotalInputTokens,
		&out.TotalOutputTokens,
		&out.EventCount,
		&out.MissingPricingEventCount,
		&out.PlateManagedCostUSD,
		&out.CustomerByokCostUSD,
		&out.PlateManagedEventCount,
		&out.CustomerByokEventCount,
	)
	if err != nil {
		return nil, huma.Error500InternalServerError("summary query failed", err)
	}

	return &GetCostSummaryOutput{Body: out}, nil
}

// ─── /cost/by-component ──────────────────────────────────────────────────

type CostByComponentRow struct {
	Component    string  `json:"component"`
	EventCount   int64   `json:"event_count"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
}

type GetCostByComponentInput struct {
	costFilters
}

type GetCostByComponentOutput struct {
	Body struct {
		From time.Time            `json:"from"`
		To   time.Time            `json:"to"`
		Rows []CostByComponentRow `json:"rows"`
	}
}

func (s *Server) handleCostByComponent(ctx context.Context, in *GetCostByComponentInput) (*GetCostByComponentOutput, error) {
	from, to, env, project, _, payer, err := resolveFilters(in.costFilters)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}

	const q = `
SELECT
  component,
  COUNT(*)                       AS event_count,
  COALESCE(SUM(total_cost_usd), 0) AS total_cost_usd,
  COALESCE(SUM(input_tokens), 0)   AS input_tokens,
  COALESCE(SUM(output_tokens), 0)  AS output_tokens
FROM ai_usage_events
WHERE created_at >= $1 AND created_at < $2
  AND ($3::text IS NULL OR environment = $3)
  AND ($4::text IS NULL OR project_id  = $4)
  AND ($5::text IS NULL OR payer       = $5)
GROUP BY component
ORDER BY total_cost_usd DESC`

	rows, err := s.db.QueryxContext(ctx, q, from, to, env, project, payer)
	if err != nil {
		return nil, huma.Error500InternalServerError("by-component query failed", err)
	}
	defer rows.Close() //nolint:errcheck

	out := &GetCostByComponentOutput{}
	out.Body.From = from
	out.Body.To = to
	for rows.Next() {
		var r CostByComponentRow
		if err := rows.Scan(&r.Component, &r.EventCount, &r.TotalCostUSD, &r.InputTokens, &r.OutputTokens); err != nil {
			return nil, huma.Error500InternalServerError("by-component scan failed", err)
		}
		out.Body.Rows = append(out.Body.Rows, r)
	}
	return out, nil
}

// ─── /cost/by-model ──────────────────────────────────────────────────────

type CostByModelRow struct {
	Provider     string  `json:"provider"`
	Model        string  `json:"model"`
	EventCount   int64   `json:"event_count"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
}

type GetCostByModelInput struct {
	costFilters
}

type GetCostByModelOutput struct {
	Body struct {
		From time.Time        `json:"from"`
		To   time.Time        `json:"to"`
		Rows []CostByModelRow `json:"rows"`
	}
}

func (s *Server) handleCostByModel(ctx context.Context, in *GetCostByModelInput) (*GetCostByModelOutput, error) {
	from, to, env, project, component, payer, err := resolveFilters(in.costFilters)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}

	const q = `
SELECT
  provider, model,
  COUNT(*)                         AS event_count,
  COALESCE(SUM(total_cost_usd), 0) AS total_cost_usd,
  COALESCE(SUM(input_tokens), 0)   AS input_tokens,
  COALESCE(SUM(output_tokens), 0)  AS output_tokens
FROM ai_usage_events
WHERE created_at >= $1 AND created_at < $2
  AND ($3::text IS NULL OR environment = $3)
  AND ($4::text IS NULL OR project_id  = $4)
  AND ($5::text IS NULL OR component   = $5)
  AND ($6::text IS NULL OR payer       = $6)
GROUP BY provider, model
ORDER BY total_cost_usd DESC`

	rows, err := s.db.QueryxContext(ctx, q, from, to, env, project, component, payer)
	if err != nil {
		return nil, huma.Error500InternalServerError("by-model query failed", err)
	}
	defer rows.Close() //nolint:errcheck

	out := &GetCostByModelOutput{}
	out.Body.From = from
	out.Body.To = to
	for rows.Next() {
		var r CostByModelRow
		if err := rows.Scan(&r.Provider, &r.Model, &r.EventCount, &r.TotalCostUSD, &r.InputTokens, &r.OutputTokens); err != nil {
			return nil, huma.Error500InternalServerError("by-model scan failed", err)
		}
		out.Body.Rows = append(out.Body.Rows, r)
	}
	return out, nil
}

// ─── /cost/by-project ────────────────────────────────────────────────────

type CostByProjectRow struct {
	ProjectID    *string `json:"project_id"`             // nil represents unattributed events (NULL project_id)
	Component    *string `json:"component,omitempty"`    // set only when ProjectID is nil — disambiguates "no project context" rows by their originating component (chat, assure, etc.)
	EventCount   int64   `json:"event_count"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
}

type GetCostByProjectInput struct {
	costFilters
}

type GetCostByProjectOutput struct {
	Body struct {
		From time.Time          `json:"from"`
		To   time.Time          `json:"to"`
		Rows []CostByProjectRow `json:"rows"`
	}
}

func (s *Server) handleCostByProject(ctx context.Context, in *GetCostByProjectInput) (*GetCostByProjectOutput, error) {
	from, to, env, _, component, payer, err := resolveFilters(in.costFilters)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}

	// NULL-project events get sub-grouped by component so the dashboard can
	// surface "chat (no project context)" vs "assure (no run context)" etc.
	// instead of lumping them all into one opaque "(unattributed)" bucket.
	// Rows with a non-null project_id stay grouped on project_id only —
	// the CASE returns NULL there, which collapses into a single row per
	// project regardless of component mix.
	const q = `
SELECT
  project_id,
  CASE WHEN project_id IS NULL THEN component END AS component,
  COUNT(*)                         AS event_count,
  COALESCE(SUM(total_cost_usd), 0) AS total_cost_usd,
  COALESCE(SUM(input_tokens), 0)   AS input_tokens,
  COALESCE(SUM(output_tokens), 0)  AS output_tokens
FROM ai_usage_events
WHERE created_at >= $1 AND created_at < $2
  AND ($3::text IS NULL OR environment = $3)
  AND ($4::text IS NULL OR component   = $4)
  AND ($5::text IS NULL OR payer       = $5)
GROUP BY project_id, CASE WHEN project_id IS NULL THEN component END
ORDER BY total_cost_usd DESC`

	rows, err := s.db.QueryxContext(ctx, q, from, to, env, component, payer)
	if err != nil {
		return nil, huma.Error500InternalServerError("by-project query failed", err)
	}
	defer rows.Close() //nolint:errcheck

	out := &GetCostByProjectOutput{}
	out.Body.From = from
	out.Body.To = to
	for rows.Next() {
		var r CostByProjectRow
		if err := rows.Scan(&r.ProjectID, &r.Component, &r.EventCount, &r.TotalCostUSD, &r.InputTokens, &r.OutputTokens); err != nil {
			return nil, huma.Error500InternalServerError("by-project scan failed", err)
		}
		out.Body.Rows = append(out.Body.Rows, r)
	}
	return out, nil
}

// ─── /cost/runs/{run_id} ─────────────────────────────────────────────────

type RunEvent struct {
	ID            string    `json:"id"`
	EventID       string    `json:"event_id"`
	CreatedAt     time.Time `json:"created_at"`
	Component     string    `json:"component"`
	Submodule     *string   `json:"submodule,omitempty"`
	Provider      string    `json:"provider"`
	Model         string    `json:"model"`
	InputTokens   int64     `json:"input_tokens"`
	OutputTokens  int64     `json:"output_tokens"`
	TotalCostUSD  float64   `json:"total_cost_usd"`
	PricingStatus string    `json:"pricing_status"`
	Status        string    `json:"status"`
	LatencyMs     *int64    `json:"latency_ms,omitempty"`
}

type RunDrilldown struct {
	RunID             string     `json:"run_id"`
	TotalCostUSD      float64    `json:"total_cost_usd"`
	TotalInputTokens  int64      `json:"total_input_tokens"`
	TotalOutputTokens int64      `json:"total_output_tokens"`
	EventCount        int        `json:"event_count"`
	Events            []RunEvent `json:"events"`
}

type GetRunCostInput struct {
	RunID string `path:"run_id" doc:"Run identifier"`
}

type GetRunCostOutput struct {
	Body RunDrilldown
}

func (s *Server) handleRunCost(ctx context.Context, in *GetRunCostInput) (*GetRunCostOutput, error) {
	if in.RunID == "" {
		return nil, huma.Error400BadRequest("run_id is required")
	}

	const q = `
SELECT id, event_id, created_at, component, submodule, provider, model,
       input_tokens, output_tokens, total_cost_usd, pricing_status, status, latency_ms
FROM ai_usage_events
WHERE run_id = $1
ORDER BY created_at ASC`

	rows, err := s.db.QueryxContext(ctx, q, in.RunID)
	if err != nil {
		return nil, huma.Error500InternalServerError("run query failed", err)
	}
	defer rows.Close() //nolint:errcheck

	out := &GetRunCostOutput{}
	out.Body.RunID = in.RunID
	for rows.Next() {
		var e RunEvent
		if err := rows.Scan(
			&e.ID, &e.EventID, &e.CreatedAt, &e.Component, &e.Submodule,
			&e.Provider, &e.Model, &e.InputTokens, &e.OutputTokens,
			&e.TotalCostUSD, &e.PricingStatus, &e.Status, &e.LatencyMs,
		); err != nil {
			return nil, huma.Error500InternalServerError("run scan failed", err)
		}
		out.Body.Events = append(out.Body.Events, e)
		out.Body.TotalCostUSD += e.TotalCostUSD
		out.Body.TotalInputTokens += e.InputTokens
		out.Body.TotalOutputTokens += e.OutputTokens
		out.Body.EventCount++
	}
	if out.Body.EventCount == 0 {
		return nil, huma.Error404NotFound(fmt.Sprintf("no events for run_id=%s", in.RunID))
	}
	return out, nil
}
