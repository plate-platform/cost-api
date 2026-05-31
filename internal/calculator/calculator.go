// Package calculator implements linear token cost math and pricing-status
// resolution per plan §11.
package calculator

import (
	"encoding/json"
	"math"

	"github.com/plate-platform/cost-api/models"
)

// Result is the calculator output for a single event.
type Result struct {
	InputCostUSD    float64
	OutputCostUSD   float64
	TotalCostUSD    float64
	PricingStatus   string // models.PricingStatus*
	PricingRowID    *string
	PricingSnapshot json.RawMessage // frozen pricing row used for this calc; nil if missing pricing
}

// Compute applies the §11.1 / §11.2 / §11.3 rules.
//
// pricing may be nil — that means no rate card row matched and the event must
// be stored with pricing_status='missing_pricing', cost=0. Tokens are still
// recorded so the event can be back-priced later by the recompute-pricing
// CLI (plan §11.5).
func Compute(inputTokens, outputTokens int64, pricing *models.PricingRow) (Result, error) {
	if pricing == nil {
		return Result{
			InputCostUSD:    0,
			OutputCostUSD:   0,
			TotalCostUSD:    0,
			PricingStatus:   models.PricingStatusMissing,
			PricingRowID:    nil,
			PricingSnapshot: nil,
		}, nil
	}

	in := tokensToCost(inputTokens, pricing.InputPricePer1MTokens)
	out := tokensToCost(outputTokens, pricing.OutputPricePer1MTokens)
	total := in + out

	status := models.PricingStatusPriced
	if total == 0 {
		// We had pricing AND we ran the calculation; the result is genuinely zero
		// (zero tokens, or a free-tier model). priced_zero distinguishes this
		// from missing_pricing so reconciliation queries can include it.
		status = models.PricingStatusPricedZero
	}

	snap := pricingSnapshotJSON(pricing)
	rowID := pricing.ID.String()

	return Result{
		InputCostUSD:    in,
		OutputCostUSD:   out,
		TotalCostUSD:    total,
		PricingStatus:   status,
		PricingRowID:    &rowID,
		PricingSnapshot: snap,
	}, nil
}

func tokensToCost(tokens int64, pricePer1M float64) float64 {
	if tokens <= 0 || pricePer1M <= 0 {
		return 0
	}
	cost := float64(tokens) / 1_000_000.0 * pricePer1M
	// Round to 8 decimal places to match NUMERIC(18,8) column precision.
	return math.Round(cost*1e8) / 1e8
}

// pricingSnapshotJSON serializes the rate-card row to a JSONB-safe form for the
// pricing_snapshot column. Per plan §9.5: any future correction of the source
// row must not silently change historical event costs.
func pricingSnapshotJSON(p *models.PricingRow) json.RawMessage {
	type snap struct {
		Provider                  string  `json:"provider"`
		Model                     string  `json:"model"`
		CustomerID                *string `json:"customer_id,omitempty"`
		InputPricePer1MTokens     float64 `json:"input_price_per_1m_tokens"`
		OutputPricePer1MTokens    float64 `json:"output_price_per_1m_tokens"`
		Currency                  string  `json:"currency"`
		EffectiveFrom             string  `json:"effective_from"`
	}
	b, err := json.Marshal(snap{
		Provider:               p.Provider,
		Model:                  p.Model,
		CustomerID:             p.CustomerID,
		InputPricePer1MTokens:  p.InputPricePer1MTokens,
		OutputPricePer1MTokens: p.OutputPricePer1MTokens,
		Currency:               p.Currency,
		EffectiveFrom:          p.EffectiveFrom.UTC().Format("2006-01-02T15:04:05Z"),
	})
	if err != nil {
		// Marshaling a fixed struct of primitives can't fail in practice, but
		// belt-and-suspenders: return an empty object rather than crash.
		return json.RawMessage(`{}`)
	}
	return b
}
