-- Plate AI Cost Dashboard — initial schema
-- See ~/.claude/plans/plate-cost-dashboard-transient-cloud.md §9, §13, §27 for design rationale.
-- 4 tables: ai_usage_events, ai_model_pricing, cost_admin_state, cost_reconciliation_reports.

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- ----------------------------------------------------------------------------
-- ai_usage_events (canonical ledger)
-- ----------------------------------------------------------------------------
CREATE TABLE ai_usage_events (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

  event_id TEXT NOT NULL UNIQUE,
  schema_version TEXT NOT NULL,

  source_system TEXT,
  source_event_id TEXT,

  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  environment TEXT NOT NULL,

  project_id TEXT,
  component TEXT NOT NULL,
  submodule TEXT,
  run_id TEXT,

  provider TEXT NOT NULL,
  model TEXT NOT NULL,

  payer TEXT NOT NULL CHECK (payer IN ('plate_managed', 'customer_byok')),
  customer_id TEXT,
  credential_source TEXT NOT NULL CHECK (credential_source IN ('plate_env_key', 'customer_key')),

  CONSTRAINT byok_requires_customer_id CHECK (
    payer != 'customer_byok' OR customer_id IS NOT NULL
  ),

  input_tokens BIGINT NOT NULL DEFAULT 0,
  output_tokens BIGINT NOT NULL DEFAULT 0,

  provider_usage JSONB,

  input_cost_usd NUMERIC(18,8) NOT NULL DEFAULT 0,
  output_cost_usd NUMERIC(18,8) NOT NULL DEFAULT 0,
  total_cost_usd NUMERIC(18,8) NOT NULL DEFAULT 0,

  usage_source   TEXT NOT NULL CHECK (usage_source   IN ('provider_usage', 'estimated', 'backfilled')),
  pricing_status TEXT NOT NULL CHECK (pricing_status IN ('priced', 'priced_zero', 'missing_pricing', 'manual_override')),

  pricing_row_id UUID,
  pricing_snapshot JSONB,

  status TEXT NOT NULL,
  error_type TEXT,

  latency_ms BIGINT,

  trace_id TEXT,
  span_id TEXT,

  retention_anchor_at TIMESTAMPTZ NOT NULL DEFAULT now(),

  metadata JSONB
);

CREATE INDEX idx_ai_usage_events_env_component_created
  ON ai_usage_events (environment, component, created_at DESC);

CREATE INDEX idx_ai_usage_events_project_component_created
  ON ai_usage_events (project_id, component, created_at DESC);

CREATE INDEX idx_ai_usage_events_run
  ON ai_usage_events (run_id);

CREATE INDEX idx_ai_usage_events_provider_model_created
  ON ai_usage_events (provider, model, created_at DESC);

CREATE INDEX idx_ai_usage_events_payer_created
  ON ai_usage_events (payer, created_at DESC);

CREATE INDEX idx_ai_usage_events_pricing_status
  ON ai_usage_events (pricing_status, created_at DESC)
  WHERE pricing_status = 'missing_pricing';

CREATE INDEX idx_ai_usage_events_retention_anchor
  ON ai_usage_events (retention_anchor_at);

-- ----------------------------------------------------------------------------
-- ai_model_pricing (versioned rate card)
-- ----------------------------------------------------------------------------
CREATE TABLE ai_model_pricing (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

  provider TEXT NOT NULL,
  model TEXT NOT NULL,

  customer_id TEXT,

  input_price_per_1m_tokens NUMERIC(18,8) NOT NULL,
  output_price_per_1m_tokens NUMERIC(18,8) NOT NULL,

  currency TEXT NOT NULL DEFAULT 'USD',

  effective_from TIMESTAMPTZ NOT NULL,
  effective_to TIMESTAMPTZ,

  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_ai_model_pricing_lookup
  ON ai_model_pricing (provider, model, customer_id, effective_from DESC);

-- ----------------------------------------------------------------------------
-- cost_admin_state (admin flags / state machine, e.g. historical_backfill_status)
-- ----------------------------------------------------------------------------
CREATE TABLE cost_admin_state (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_by TEXT
);

-- Seed: historical_backfill_status defaults to 'complete' for greenfield
-- deployments — cost-api ships in the same release as everything else in
-- the customer install, so there is no pre-cost-api Assure usage to
-- backfill. The launch banner (plan §17.4) stays hidden by default.
--
-- Migration path (Plate-internal Assure that pre-dates cost-api): the
-- operator flips this row to 'not_started' BEFORE invoking
-- ./cmd/backfill-assure, which then advances it to 'in_progress' for the
-- duration of the run:
--
--     UPDATE cost_admin_state
--        SET value='not_started', updated_by='<your-name>', updated_at=now()
--      WHERE key='historical_backfill_status';
--
-- ON CONFLICT DO NOTHING means existing rows from older deployments
-- (where this migration already ran with the old 'not_started' seed) are
-- left untouched — they keep whatever state the operator put them in.
INSERT INTO cost_admin_state (key, value, updated_by)
VALUES ('historical_backfill_status', 'complete', 'migration')
ON CONFLICT (key) DO NOTHING;

-- ----------------------------------------------------------------------------
-- cost_reconciliation_reports (monthly reports, 7-year retention)
-- ----------------------------------------------------------------------------
CREATE TABLE cost_reconciliation_reports (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  report_month DATE NOT NULL,
  provider TEXT NOT NULL,
  model TEXT NOT NULL,

  plate_total_cost_usd  NUMERIC(18,8) NOT NULL,
  provider_invoice_usd  NUMERIC(18,8),
  variance_pct          NUMERIC(8,4),
  variance_status       TEXT NOT NULL CHECK (variance_status IN ('ok', 'investigate', 'pending_invoice')),

  details JSONB,

  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),

  UNIQUE (report_month, provider, model)
);

CREATE INDEX idx_cost_reconciliation_reports_month
  ON cost_reconciliation_reports (report_month DESC);
