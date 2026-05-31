package backfill

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDeterministicEventID_Stable(t *testing.T) {
	a := DeterministicEventID(SourceAssureLegacy, "run-abc-123")
	b := DeterministicEventID(SourceAssureLegacy, "run-abc-123")
	if a != b {
		t.Errorf("same input → different ids: %s vs %s", a, b)
	}
}

func TestDeterministicEventID_DifferentRunsDiffer(t *testing.T) {
	a := DeterministicEventID(SourceAssureLegacy, "run-abc-123")
	b := DeterministicEventID(SourceAssureLegacy, "run-abc-124")
	if a == b {
		t.Errorf("different inputs collided: %s", a)
	}
}

func TestDeterministicEventID_DifferentSourcesDiffer(t *testing.T) {
	a := DeterministicEventID(SourceAssureLegacy, "run-abc-123")
	b := DeterministicEventID(SourceAgentsFactoryLegacy, "run-abc-123")
	if a == b {
		t.Errorf("different source systems collided on the same id: %s", a)
	}
}

func TestDeterministicEventID_FormatIsUUID(t *testing.T) {
	id := DeterministicEventID(SourceAssureLegacy, "x")
	if len(id) != 36 || strings.Count(id, "-") != 4 {
		t.Errorf("expected UUID format, got %q", id)
	}
}

func TestMapAssureTestRun_SkipsZeroTokens(t *testing.T) {
	opts := AssureBackfillOptions{
		Environment:         "prod",
		MigrationAnchorTime: time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
	}
	_, ok := MapAssureTestRun(AssureTestRun{ID: "r1"}, opts)
	if ok {
		t.Errorf("expected to skip TestRun with zero tokens")
	}
}

func TestMapAssureTestRun_HappyPath(t *testing.T) {
	started := time.Date(2026, 1, 15, 9, 30, 0, 0, time.UTC)
	pid := "proj-abc"
	opts := AssureBackfillOptions{
		Environment:         "prod",
		MigrationAnchorTime: time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
	}
	ev, ok := MapAssureTestRun(AssureTestRun{
		ID:               "run-001",
		ProjectID:        &pid,
		StartedAt:        &started,
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		TotalTokens:      2_000_000,
	}, opts)
	if !ok {
		t.Fatal("expected mapping to succeed")
	}

	// Costs derived from the legacy hardcoded Gemini rates.
	if ev.InputCostUSD != 3.50 {
		t.Errorf("input_cost = %v, want 3.50", ev.InputCostUSD)
	}
	if ev.OutputCostUSD != 10.50 {
		t.Errorf("output_cost = %v, want 10.50", ev.OutputCostUSD)
	}
	if ev.TotalCostUSD != 14.00 {
		t.Errorf("total_cost = %v, want 14.00", ev.TotalCostUSD)
	}

	// Migration semantics — plan §18.
	if ev.UsageSource != "backfilled" {
		t.Errorf("usage_source = %q, want backfilled", ev.UsageSource)
	}
	if ev.PricingStatus != "manual_override" {
		t.Errorf("pricing_status = %q, want manual_override", ev.PricingStatus)
	}
	if ev.Component != "assure" {
		t.Errorf("component = %q, want assure", ev.Component)
	}
	if ev.SourceSystem != SourceAssureLegacy {
		t.Errorf("source_system = %q, want %q", ev.SourceSystem, SourceAssureLegacy)
	}
	if ev.SourceEventID != "run-001" {
		t.Errorf("source_event_id = %q, want run-001", ev.SourceEventID)
	}

	// Timestamps: created_at preserves the original activity time;
	// retention_anchor_at is the migration date so cleanup doesn't immediately
	// delete the row we just migrated.
	if !ev.CreatedAt.Equal(started) {
		t.Errorf("created_at = %v, want %v (original StartedAt)", ev.CreatedAt, started)
	}
	if !ev.RetentionAnchorAt.Equal(opts.MigrationAnchorTime) {
		t.Errorf("retention_anchor_at = %v, want %v (migration anchor)", ev.RetentionAnchorAt, opts.MigrationAnchorTime)
	}
}

func TestMapAssureTestRun_NoStartedAt_UsesMigrationAnchor(t *testing.T) {
	opts := AssureBackfillOptions{
		Environment:         "prod",
		MigrationAnchorTime: time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
	}
	ev, _ := MapAssureTestRun(AssureTestRun{
		ID:           "r1",
		PromptTokens: 100,
	}, opts)
	if !ev.CreatedAt.Equal(opts.MigrationAnchorTime) {
		t.Errorf("missing started_at should fall back to MigrationAnchorTime, got %v", ev.CreatedAt)
	}
}

func TestMapAssureTestRun_ProviderUsageShape(t *testing.T) {
	opts := AssureBackfillOptions{
		Environment:         "prod",
		MigrationAnchorTime: time.Now().UTC(),
	}
	ev, _ := MapAssureTestRun(AssureTestRun{
		ID:               "r1",
		PromptTokens:     100,
		CompletionTokens: 50,
		TotalTokens:      150,
	}, opts)

	var parsed map[string]interface{}
	if err := json.Unmarshal(ev.ProviderUsageJSON, &parsed); err != nil {
		t.Fatalf("provider_usage is not valid JSON: %v", err)
	}
	if parsed["_source"] != "raw" {
		t.Errorf("_source = %v, want raw", parsed["_source"])
	}
	if parsed["_provider"] != LegacyGeminiProvider {
		t.Errorf("_provider = %v, want %s", parsed["_provider"], LegacyGeminiProvider)
	}
	if parsed["input_tokens"].(float64) != 100 {
		t.Errorf("input_tokens = %v, want 100", parsed["input_tokens"])
	}
}

func TestMapAssureTestRun_PricingSnapshot(t *testing.T) {
	opts := AssureBackfillOptions{
		Environment:         "prod",
		MigrationAnchorTime: time.Now().UTC(),
	}
	ev, _ := MapAssureTestRun(AssureTestRun{
		ID:           "r1",
		PromptTokens: 100,
	}, opts)

	var snap map[string]interface{}
	if err := json.Unmarshal(ev.PricingSnapshotJSON, &snap); err != nil {
		t.Fatalf("pricing_snapshot is not valid JSON: %v", err)
	}
	if snap["source"] != "legacy_assure_hardcoded" {
		t.Errorf("snapshot.source = %v, want legacy_assure_hardcoded", snap["source"])
	}
	if snap["input_price_per_1m_tokens"].(float64) != LegacyGeminiInputUSDPer1M {
		t.Errorf("snapshot.input_price = %v, want %v", snap["input_price_per_1m_tokens"], LegacyGeminiInputUSDPer1M)
	}
}

func TestMapAssureTestRun_CustomerIDPropagates(t *testing.T) {
	customer := "acme"
	opts := AssureBackfillOptions{
		Environment:         "prod",
		CustomerID:          &customer,
		MigrationAnchorTime: time.Now().UTC(),
	}
	ev, _ := MapAssureTestRun(AssureTestRun{
		ID:           "r1",
		PromptTokens: 100,
	}, opts)
	if ev.CustomerID == nil || *ev.CustomerID != "acme" {
		t.Errorf("customer_id = %v, want acme", ev.CustomerID)
	}
}
