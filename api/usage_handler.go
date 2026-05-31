package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/plate-platform/cost-api/internal/calculator"
	"github.com/plate-platform/cost-api/internal/pricing"
	"github.com/plate-platform/cost-api/models"
)

type PostUsageEventInput struct {
	Body models.UsageEventInput
}

type PostUsageEventOutput struct {
	Body models.UsageEventResponse
}

// handlePostUsageEvent implements §10.2 idempotent insert + §11 cost calculation
// + §9.4 pricing lookup + §9.5 snapshot capture.
//
// Idempotency: we attempt INSERT ... ON CONFLICT (event_id) DO NOTHING. If no row
// was inserted (zero rows returned), we look up the existing row and return its
// stored cost with duplicate=true. No double-counting.
func (s *Server) handlePostUsageEvent(ctx context.Context, in *PostUsageEventInput) (*PostUsageEventOutput, error) {
	ev := in.Body
	s.metrics.incReceived()

	if err := validateUsageEvent(&ev); err != nil {
		s.metrics.incRejected()
		return nil, huma.Error400BadRequest(err.Error())
	}

	// Pricing lookup. Missing pricing is allowed (plan §11.5 recompute later).
	eventAt := time.Now().UTC()
	row, err := s.pricing.Lookup(ctx, ev.Provider, ev.Model, ev.CustomerID, eventAt)
	if err != nil && !errors.Is(err, pricing.ErrNoMatch) {
		return nil, huma.Error500InternalServerError("pricing lookup failed", err)
	}

	// Compute. row may be nil — calculator handles that path.
	result, err := calculator.Compute(ev.InputTokens, ev.OutputTokens, row)
	if err != nil {
		return nil, huma.Error500InternalServerError("compute failed", err)
	}

	if result.PricingStatus == models.PricingStatusMissing {
		s.metrics.incMissingPricing()
		// Plan §9.4: log a warning so ops sees this in `/admin/unpriced-events`.
		fmt.Printf("[cost-api] missing_pricing: provider=%s model=%s customer_id=%v\n",
			ev.Provider, ev.Model, ev.CustomerID)
	}

	// Build the row to insert.
	insertedID := uuid.New()
	providerUsageJSON, err := marshalProviderUsage(ev.ProviderUsage)
	if err != nil {
		return nil, huma.Error400BadRequest("invalid provider_usage: " + err.Error())
	}

	retentionAnchor := eventAt
	if ev.RetentionAnchorAt != nil {
		retentionAnchor = *ev.RetentionAnchorAt
	}

	// pricingRowID nullable handling
	var pricingRowID *uuid.UUID
	if result.PricingRowID != nil {
		parsed, parseErr := uuid.Parse(*result.PricingRowID)
		if parseErr == nil {
			pricingRowID = &parsed
		}
	}

	var insertedCount int
	err = s.db.QueryRowxContext(ctx, `
INSERT INTO ai_usage_events
  (id, event_id, schema_version,
   source_system, source_event_id,
   created_at, environment,
   project_id, component, submodule, run_id,
   provider, model,
   payer, customer_id, credential_source,
   input_tokens, output_tokens, provider_usage,
   input_cost_usd, output_cost_usd, total_cost_usd,
   usage_source, pricing_status,
   pricing_row_id, pricing_snapshot,
   status, error_type, latency_ms,
   trace_id, span_id,
   retention_anchor_at,
   metadata)
VALUES ($1, $2, $3,
        $4, $5,
        $6, $7,
        $8, $9, $10, $11,
        $12, $13,
        $14, $15, $16,
        $17, $18, $19,
        $20, $21, $22,
        $23, $24,
        $25, $26,
        $27, $28, $29,
        $30, $31,
        $32,
        $33)
ON CONFLICT (event_id) DO NOTHING
RETURNING 1`,
		insertedID, ev.EventID, ev.SchemaVersion,
		ev.SourceSystem, ev.SourceEventID,
		eventAt, ev.Environment,
		ev.ProjectID, ev.Component, ev.Submodule, ev.RunID,
		ev.Provider, ev.Model,
		ev.Payer, ev.CustomerID, ev.CredentialSource,
		ev.InputTokens, ev.OutputTokens, providerUsageJSON,
		result.InputCostUSD, result.OutputCostUSD, result.TotalCostUSD,
		ev.UsageSource, result.PricingStatus,
		pricingRowID, result.PricingSnapshot,
		ev.Status, ev.ErrorType, ev.LatencyMs,
		ev.TraceID, ev.SpanID,
		retentionAnchor,
		nullableJSON(ev.Metadata),
	).Scan(&insertedCount)

	if err == nil {
		// Fresh insert.
		return &PostUsageEventOutput{Body: models.UsageEventResponse{
			ID:            insertedID,
			EventID:       ev.EventID,
			TotalCostUSD:  result.TotalCostUSD,
			UsageSource:   ev.UsageSource,
			PricingStatus: result.PricingStatus,
			Duplicate:     false,
		}}, nil
	}

	// ErrNoRows on the RETURNING means ON CONFLICT triggered — event_id already exists.
	if !isNoRowsErr(err) {
		return nil, huma.Error500InternalServerError("insert failed", err)
	}

	// Idempotent path: return the existing row's stored cost.
	existing, err := s.fetchExistingEvent(ctx, ev.EventID)
	if err != nil {
		return nil, huma.Error500InternalServerError("fetch existing failed", err)
	}
	existing.Duplicate = true
	return &PostUsageEventOutput{Body: *existing}, nil
}

func (s *Server) fetchExistingEvent(ctx context.Context, eventID string) (*models.UsageEventResponse, error) {
	var resp models.UsageEventResponse
	err := s.db.QueryRowxContext(ctx, `
SELECT id, event_id, total_cost_usd, usage_source, pricing_status
FROM   ai_usage_events
WHERE  event_id = $1`, eventID).Scan(
		&resp.ID, &resp.EventID, &resp.TotalCostUSD, &resp.UsageSource, &resp.PricingStatus)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ----- validation -----

func validateUsageEvent(ev *models.UsageEventInput) error {
	if ev.EventID == "" {
		return errors.New("event_id is required")
	}
	if ev.SchemaVersion == "" {
		return errors.New("schema_version is required")
	}
	if ev.Environment == "" {
		return errors.New("environment is required")
	}
	if !isValidEnvironment(ev.Environment) {
		return fmt.Errorf("invalid environment %q (allowed: dev, staging, prod, sandbox)", ev.Environment)
	}
	if ev.Component == "" {
		return errors.New("component is required")
	}
	if ev.Provider == "" {
		return errors.New("provider is required")
	}
	if ev.Model == "" {
		return errors.New("model is required")
	}
	if !isValidPayer(ev.Payer) {
		return fmt.Errorf("invalid payer %q", ev.Payer)
	}
	if !isValidCredentialSource(ev.CredentialSource) {
		return fmt.Errorf("invalid credential_source %q (allowed: plate_env_key, customer_key)", ev.CredentialSource)
	}
	if !isValidUsageSource(ev.UsageSource) {
		return fmt.Errorf("invalid usage_source %q", ev.UsageSource)
	}
	if !isValidStatus(ev.Status) {
		return fmt.Errorf("invalid status %q", ev.Status)
	}
	if ev.Payer == models.PayerCustomerBYOK && (ev.CustomerID == nil || *ev.CustomerID == "") {
		return errors.New("customer_id is required when payer=customer_byok")
	}
	if ev.InputTokens < 0 || ev.OutputTokens < 0 {
		return errors.New("token counts must be non-negative")
	}
	return nil
}

func isValidEnvironment(e string) bool {
	switch e {
	case models.EnvDev, models.EnvStaging, models.EnvProd, models.EnvSandbox:
		return true
	}
	return false
}

func isValidPayer(p string) bool {
	return p == models.PayerPlateManaged || p == models.PayerCustomerBYOK
}

func isValidCredentialSource(c string) bool {
	return c == models.CredSourcePlateEnvKey || c == models.CredSourceCustomerKey
}

func isValidUsageSource(u string) bool {
	switch u {
	case models.UsageSourceProvider, models.UsageSourceEstimated, models.UsageSourceBackfilled:
		return true
	}
	return false
}

func isValidStatus(s string) bool {
	switch s {
	case models.StatusSuccess, models.StatusFailed, models.StatusTimeout, models.StatusAborted, models.StatusPartial:
		return true
	}
	return false
}

// ----- helpers -----

func marshalProviderUsage(pu *models.ProviderUsage) (interface{}, error) {
	if pu == nil {
		return nil, nil
	}
	b, err := json.Marshal(pu)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func nullableJSON(raw json.RawMessage) interface{} {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}

// isNoRowsErr is true when sql.ErrNoRows fires on a RETURNING — i.e. the
// ON CONFLICT branch triggered and no row was returned.
func isNoRowsErr(err error) bool {
	return err != nil && err.Error() == "sql: no rows in result set"
}
