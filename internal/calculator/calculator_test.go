package calculator

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/plate-platform/cost-api/models"
)

func sampleRow() *models.PricingRow {
	return &models.PricingRow{
		ID:                     uuid.New(),
		Provider:               "anthropic",
		Model:                  "claude-sonnet-4-6",
		InputPricePer1MTokens:  3.00,
		OutputPricePer1MTokens: 15.00,
		Currency:               "USD",
		EffectiveFrom:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func TestCompute_HappyPath(t *testing.T) {
	r, err := Compute(1_000_000, 1_000_000, sampleRow())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if r.InputCostUSD != 3.00 {
		t.Errorf("input cost = %v, want 3.00", r.InputCostUSD)
	}
	if r.OutputCostUSD != 15.00 {
		t.Errorf("output cost = %v, want 15.00", r.OutputCostUSD)
	}
	if r.TotalCostUSD != 18.00 {
		t.Errorf("total cost = %v, want 18.00", r.TotalCostUSD)
	}
	if r.PricingStatus != models.PricingStatusPriced {
		t.Errorf("pricing_status = %q, want %q", r.PricingStatus, models.PricingStatusPriced)
	}
	if r.PricingRowID == nil {
		t.Error("pricing_row_id should be set")
	}
	if len(r.PricingSnapshot) == 0 {
		t.Error("pricing_snapshot should be populated")
	}
}

func TestCompute_FractionalTokens(t *testing.T) {
	// 2400 input × $3/1M = 0.0072; 650 output × $15/1M = 0.00975
	r, _ := Compute(2400, 650, sampleRow())
	if r.InputCostUSD != 0.0072 {
		t.Errorf("input cost = %v, want 0.0072", r.InputCostUSD)
	}
	if r.OutputCostUSD != 0.00975 {
		t.Errorf("output cost = %v, want 0.00975", r.OutputCostUSD)
	}
	if r.TotalCostUSD != 0.01695 {
		t.Errorf("total cost = %v, want 0.01695", r.TotalCostUSD)
	}
}

func TestCompute_ZeroOutput(t *testing.T) {
	r, _ := Compute(1000, 0, sampleRow())
	if r.OutputCostUSD != 0 {
		t.Errorf("output cost should be 0 when output_tokens=0, got %v", r.OutputCostUSD)
	}
	if r.PricingStatus != models.PricingStatusPriced {
		t.Errorf("pricing_status = %q, want %q (still priced even with output=0)",
			r.PricingStatus, models.PricingStatusPriced)
	}
}

func TestCompute_ZeroTokens_PricedZero(t *testing.T) {
	// Plan §9.1 matrix: when tokens are real but cost rounds to 0, status is priced_zero.
	r, _ := Compute(0, 0, sampleRow())
	if r.TotalCostUSD != 0 {
		t.Errorf("total cost should be 0, got %v", r.TotalCostUSD)
	}
	if r.PricingStatus != models.PricingStatusPricedZero {
		t.Errorf("pricing_status = %q, want %q",
			r.PricingStatus, models.PricingStatusPricedZero)
	}
}

func TestCompute_NilPricing_MissingPricing(t *testing.T) {
	// Plan §11.5: no pricing row → store with missing_pricing, cost=0,
	// awaiting recompute-pricing CLI.
	r, _ := Compute(2400, 650, nil)
	if r.TotalCostUSD != 0 {
		t.Errorf("total cost should be 0 when pricing is nil, got %v", r.TotalCostUSD)
	}
	if r.PricingStatus != models.PricingStatusMissing {
		t.Errorf("pricing_status = %q, want %q", r.PricingStatus, models.PricingStatusMissing)
	}
	if r.PricingRowID != nil {
		t.Error("pricing_row_id should be nil when pricing is nil")
	}
	if r.PricingSnapshot != nil {
		t.Error("pricing_snapshot should be nil when pricing is nil")
	}
}

func TestCompute_NegativeTokens_ClampedToZero(t *testing.T) {
	// Defensive: callers should never send negative tokens (validation rejects),
	// but the calculator must not produce negative cost if it slips through.
	r, _ := Compute(-100, -50, sampleRow())
	if r.InputCostUSD != 0 || r.OutputCostUSD != 0 {
		t.Errorf("negative tokens should produce zero cost, got input=%v output=%v",
			r.InputCostUSD, r.OutputCostUSD)
	}
}

func TestCompute_PricingSnapshot_Frozen(t *testing.T) {
	// Plan §9.5: pricing_snapshot must capture provider, model, prices, currency,
	// effective_from — even if the source row is later corrected, historical cost stays.
	row := sampleRow()
	r, _ := Compute(1000, 1000, row)

	var snap map[string]interface{}
	if err := json.Unmarshal(r.PricingSnapshot, &snap); err != nil {
		t.Fatalf("snapshot is invalid JSON: %v", err)
	}
	if snap["provider"] != "anthropic" {
		t.Errorf("snapshot.provider = %v, want anthropic", snap["provider"])
	}
	if snap["model"] != "claude-sonnet-4-6" {
		t.Errorf("snapshot.model = %v, want claude-sonnet-4-6", snap["model"])
	}
	if snap["input_price_per_1m_tokens"] != 3.00 {
		t.Errorf("snapshot.input_price_per_1m_tokens = %v, want 3.00", snap["input_price_per_1m_tokens"])
	}
	if snap["currency"] != "USD" {
		t.Errorf("snapshot.currency = %v, want USD", snap["currency"])
	}
	if snap["effective_from"] != "2026-01-01T00:00:00Z" {
		t.Errorf("snapshot.effective_from = %v, want 2026-01-01T00:00:00Z", snap["effective_from"])
	}
}
