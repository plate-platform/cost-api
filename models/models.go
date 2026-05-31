package models

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ----- Enum/const values (mirror DB CHECK constraints, plan §9.1) -----

const (
	PayerPlateManaged = "plate_managed"
	PayerCustomerBYOK = "customer_byok"

	CredSourcePlateEnvKey = "plate_env_key"
	CredSourceCustomerKey = "customer_key"

	UsageSourceProvider   = "provider_usage"
	UsageSourceEstimated  = "estimated"
	UsageSourceBackfilled = "backfilled"

	PricingStatusPriced          = "priced"
	PricingStatusPricedZero      = "priced_zero"
	PricingStatusMissing         = "missing_pricing"
	PricingStatusManualOverride  = "manual_override"

	StatusSuccess = "success"
	StatusFailed  = "failed"
	StatusTimeout = "timeout"
	StatusAborted = "aborted"
	StatusPartial = "partial"

	EnvDev     = "dev"
	EnvStaging = "staging"
	EnvProd    = "prod"
	EnvSandbox = "sandbox"
)

// ProviderUsage is the normalized shape (plan §9.2). Both helpers populate this;
// cost-api stores it verbatim as the provider_usage JSONB column.
// Optional fields use *int64 so "not reported" (nil) is distinguishable from "0".
type ProviderUsage struct {
	Source            string          `json:"_source"`              // "ai-sdk" | "raw"
	Provider          string          `json:"_provider"`            // canonical provider name (anthropic | openai | google)
	InputTokens       int64           `json:"input_tokens"`
	OutputTokens      int64           `json:"output_tokens"`
	TotalTokens       int64           `json:"total_tokens"`
	CacheReadTokens   *int64          `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens  *int64          `json:"cache_write_tokens,omitempty"`
	ReasoningTokens   *int64          `json:"reasoning_tokens,omitempty"`
	RawUsage          json.RawMessage `json:"raw_usage,omitempty"`
}

// UsageEventInput is the request payload for POST /api/v1/usage/events.
// Maps to ai_usage_events columns; cost-api fills in priced columns + pricing_snapshot.
type UsageEventInput struct {
	EventID       string `json:"event_id"`
	SchemaVersion string `json:"schema_version"`

	SourceSystem  *string `json:"source_system,omitempty"`
	SourceEventID *string `json:"source_event_id,omitempty"`

	Environment string  `json:"environment"`
	ProjectID   *string `json:"project_id,omitempty"`
	Component   string  `json:"component"`
	Submodule   *string `json:"submodule,omitempty"`
	RunID       *string `json:"run_id,omitempty"`

	Provider string `json:"provider"`
	Model    string `json:"model"`

	Payer            string  `json:"payer"`
	CustomerID       *string `json:"customer_id,omitempty"`
	CredentialSource string  `json:"credential_source"`

	InputTokens   int64          `json:"input_tokens"`
	OutputTokens  int64          `json:"output_tokens"`
	ProviderUsage *ProviderUsage `json:"provider_usage,omitempty"`

	UsageSource string `json:"usage_source"`

	Status    string  `json:"status"`
	ErrorType *string `json:"error_type,omitempty"`

	LatencyMs *int64 `json:"latency_ms,omitempty"`

	TraceID *string `json:"trace_id,omitempty"`
	SpanID  *string `json:"span_id,omitempty"`

	// RetentionAnchorAt overrides the default (now()) for backfilled rows.
	// Phase 5 migration sets this to the migration date. Live calls omit it.
	RetentionAnchorAt *time.Time `json:"retention_anchor_at,omitempty"`

	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// UsageEventResponse is returned from POST /usage/events.
type UsageEventResponse struct {
	ID            uuid.UUID `json:"id"`
	EventID       string    `json:"event_id"`
	TotalCostUSD  float64   `json:"total_cost_usd"`
	UsageSource   string    `json:"usage_source"`
	PricingStatus string    `json:"pricing_status"`
	Duplicate     bool      `json:"duplicate"` // true if event_id already existed (idempotent no-op)
}

// PricingRow represents an ai_model_pricing row.
type PricingRow struct {
	ID                     uuid.UUID    `db:"id"                          json:"id"`
	Provider               string       `db:"provider"                    json:"provider"`
	Model                  string       `db:"model"                       json:"model"`
	CustomerID             *string      `db:"customer_id"                 json:"customer_id,omitempty"`
	InputPricePer1MTokens  float64      `db:"input_price_per_1m_tokens"   json:"input_price_per_1m_tokens"`
	OutputPricePer1MTokens float64      `db:"output_price_per_1m_tokens"  json:"output_price_per_1m_tokens"`
	Currency               string       `db:"currency"                    json:"currency"`
	EffectiveFrom          time.Time    `db:"effective_from"              json:"effective_from"`
	EffectiveTo            sql.NullTime `db:"effective_to"                json:"effective_to,omitempty"`
	CreatedAt              time.Time    `db:"created_at"                  json:"created_at"`
}

// AdminState row.
type AdminState struct {
	Key       string    `db:"key"        json:"key"`
	Value     string    `db:"value"      json:"value"`
	UpdatedAt time.Time `db:"updated_at" json:"updated_at"`
	UpdatedBy *string   `db:"updated_by" json:"updated_by,omitempty"`
}

// ReconciliationReport row.
type ReconciliationReport struct {
	ID                 uuid.UUID `db:"id"                    json:"id"`
	ReportMonth        time.Time `db:"report_month"          json:"report_month"`
	Provider           string    `db:"provider"              json:"provider"`
	Model              string    `db:"model"                 json:"model"`
	PlateTotalCostUSD  float64   `db:"plate_total_cost_usd"  json:"plate_total_cost_usd"`
	ProviderInvoiceUSD *float64  `db:"provider_invoice_usd"  json:"provider_invoice_usd,omitempty"`
	VariancePct        *float64  `db:"variance_pct"          json:"variance_pct,omitempty"`
	VarianceStatus     string    `db:"variance_status"       json:"variance_status"`
	Details            json.RawMessage `db:"details"         json:"details,omitempty"`
	CreatedAt          time.Time `db:"created_at"            json:"created_at"`
}
