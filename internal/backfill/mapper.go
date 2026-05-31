// Package backfill maps legacy AI usage records into ai_usage_events rows
// per plan §18. Pure functions — no DB access — so the mapping logic can be
// unit-tested independently of either source or target schema.
package backfill

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// SourceSystem constants — see plan §9.7. Values are written to the
// source_system column on backfilled rows so debugging the migration is
// straightforward.
const (
	SourceAssureLegacy         = "assure_legacy"
	SourceAgentsFactoryLegacy  = "agents_factory_legacy"
)

// NamespaceCostAPI is the UUIDv5 namespace used for all backfilled event_ids.
// Stable forever — re-running the backfill against the same source rows
// produces identical UUIDs, which makes the cost-api INSERT ON CONFLICT path
// silently dedupe.
//
// Do NOT regenerate this UUID — that would break idempotency for everyone
// who already has backfilled rows.
var NamespaceCostAPI = uuid.MustParse("5e7a1d2b-3c4f-4a8b-9e6c-1f2d3e4a5b6c")

// DeterministicEventID returns a UUIDv5 over (source_system, source_event_id).
// Per plan §18: the same legacy row always maps to the same event_id.
func DeterministicEventID(sourceSystem, sourceEventID string) string {
	name := sourceSystem + ":" + sourceEventID
	return uuid.NewSHA1(NamespaceCostAPI, []byte(name)).String()
}

// Pricing constants from the legacy Assure cost-metrics handler.
// Reference: apis/assure/drivers/postgres_storage.go GetCostMetrics().
// Used in `manual_override` pricing mode so backfilled cost matches the
// totals the legacy /api/v1/cost-metrics endpoint has been reporting.
const (
	LegacyGeminiInputUSDPer1M  = 3.50
	LegacyGeminiOutputUSDPer1M = 10.50

	// LegacyGeminiProvider/Model are the values the legacy code hardcoded —
	// every Assure TestRun's token_usage was charged at these rates regardless
	// of which model was actually used. We carry that assumption forward in
	// backfilled rows.
	LegacyGeminiProvider = "google"
	LegacyGeminiModel    = "gemini-1.5-pro"
)

// AssureTestRun is the subset of fields the Assure schema gives us.
type AssureTestRun struct {
	ID              string
	ProjectID       *string
	StartedAt       *time.Time
	PromptTokens    int64
	CompletionTokens int64
	TotalTokens     int64
}

// AssureBackfillOptions carries the policy decisions the operator made on
// the command line — kept on a struct so it can be passed verbatim into the
// mapper for unit testing.
type AssureBackfillOptions struct {
	Environment         string  // PLATE_ENV-equivalent tag for backfilled rows
	CustomerID          *string // optional; legacy rows had no customer concept
	MigrationAnchorTime time.Time
}

// BackfilledEvent mirrors the columns we INSERT into ai_usage_events. We use
// our own struct (not models.UsageEventInput) to make the field set explicit
// for the backfill case.
type BackfilledEvent struct {
	EventID             string
	SchemaVersion       string
	SourceSystem        string
	SourceEventID       string
	CreatedAt           time.Time
	Environment         string
	ProjectID           *string
	Component           string
	Submodule           string
	RunID               string
	Provider            string
	Model               string
	Payer               string
	CustomerID          *string
	CredentialSource    string
	InputTokens         int64
	OutputTokens        int64
	ProviderUsageJSON   json.RawMessage
	InputCostUSD        float64
	OutputCostUSD       float64
	TotalCostUSD        float64
	UsageSource         string
	PricingStatus       string
	PricingSnapshotJSON json.RawMessage
	Status              string
	RetentionAnchorAt   time.Time
}

// MapAssureTestRun converts one TestRun into a BackfilledEvent. Returns
// (event, true) when the row is mappable, (zero, false) when there are no
// tokens recorded (skip — the live cost dashboard doesn't show those either).
func MapAssureTestRun(r AssureTestRun, opts AssureBackfillOptions) (BackfilledEvent, bool) {
	// Skip rows with no AI activity — nothing meaningful to backfill.
	if r.TotalTokens <= 0 && r.PromptTokens <= 0 && r.CompletionTokens <= 0 {
		return BackfilledEvent{}, false
	}

	createdAt := opts.MigrationAnchorTime
	if r.StartedAt != nil {
		createdAt = r.StartedAt.UTC()
	}

	// Legacy pricing — frozen at the values the legacy /cost-metrics endpoint
	// used. plan §11.3 lets pricing_status=manual_override carry verbatim
	// historical charges without going through a pricing row.
	input := float64(r.PromptTokens) / 1_000_000.0 * LegacyGeminiInputUSDPer1M
	output := float64(r.CompletionTokens) / 1_000_000.0 * LegacyGeminiOutputUSDPer1M
	total := input + output

	snap := legacyPricingSnapshot()

	usage := legacyProviderUsage(r)

	return BackfilledEvent{
		EventID:             DeterministicEventID(SourceAssureLegacy, r.ID),
		SchemaVersion:       "1.0",
		SourceSystem:        SourceAssureLegacy,
		SourceEventID:       r.ID,
		CreatedAt:           createdAt,
		Environment:         opts.Environment,
		ProjectID:           r.ProjectID,
		Component:           "assure",
		Submodule:           "unknown_legacy",
		RunID:               r.ID,
		Provider:            LegacyGeminiProvider,
		Model:               LegacyGeminiModel,
		Payer:               "plate_managed",
		CustomerID:          opts.CustomerID,
		CredentialSource:    "plate_env_key",
		InputTokens:         r.PromptTokens,
		OutputTokens:        r.CompletionTokens,
		ProviderUsageJSON:   usage,
		InputCostUSD:        input,
		OutputCostUSD:       output,
		TotalCostUSD:        total,
		UsageSource:         "backfilled",
		PricingStatus:       "manual_override",
		PricingSnapshotJSON: snap,
		Status:              "success",
		// Plan §27 retention is anchored on migration date, not on the
		// legacy created_at — otherwise the next cleanup would wipe rows we
		// just migrated.
		RetentionAnchorAt: opts.MigrationAnchorTime,
	}, true
}

func legacyProviderUsage(r AssureTestRun) json.RawMessage {
	type rawUsage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
	}
	body := struct {
		Source       string   `json:"_source"`
		Provider     string   `json:"_provider"`
		InputTokens  int64    `json:"input_tokens"`
		OutputTokens int64    `json:"output_tokens"`
		TotalTokens  int64    `json:"total_tokens"`
		RawUsage     rawUsage `json:"raw_usage"`
	}{
		Source:       "raw",
		Provider:     LegacyGeminiProvider,
		InputTokens:  r.PromptTokens,
		OutputTokens: r.CompletionTokens,
		TotalTokens:  r.TotalTokens,
		RawUsage: rawUsage{
			PromptTokens:     r.PromptTokens,
			CompletionTokens: r.CompletionTokens,
			TotalTokens:      r.TotalTokens,
		},
	}
	b, err := json.Marshal(body)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

func legacyPricingSnapshot() json.RawMessage {
	body := struct {
		Provider               string  `json:"provider"`
		Model                  string  `json:"model"`
		InputPricePer1MTokens  float64 `json:"input_price_per_1m_tokens"`
		OutputPricePer1MTokens float64 `json:"output_price_per_1m_tokens"`
		Currency               string  `json:"currency"`
		Source                 string  `json:"source"`
	}{
		Provider:               LegacyGeminiProvider,
		Model:                  LegacyGeminiModel,
		InputPricePer1MTokens:  LegacyGeminiInputUSDPer1M,
		OutputPricePer1MTokens: LegacyGeminiOutputUSDPer1M,
		Currency:               "USD",
		Source:                 "legacy_assure_hardcoded",
	}
	b, err := json.Marshal(body)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}
