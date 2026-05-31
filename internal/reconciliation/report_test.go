package reconciliation

import (
	"math"
	"testing"
	"time"
)

func TestParseMonth(t *testing.T) {
	got, err := ParseMonth("2026-05")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseMonth_Invalid(t *testing.T) {
	if _, err := ParseMonth("2026-13"); err == nil {
		t.Error("expected error for invalid month")
	}
	if _, err := ParseMonth("not-a-month"); err == nil {
		t.Error("expected error for malformed month string")
	}
}

func TestNextMonth_MidYear(t *testing.T) {
	may := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	june := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if !NextMonth(may).Equal(june) {
		t.Errorf("got %v, want %v", NextMonth(may), june)
	}
}

func TestNextMonth_YearBoundary(t *testing.T) {
	dec := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	jan := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if !NextMonth(dec).Equal(jan) {
		t.Errorf("got %v, want %v", NextMonth(dec), jan)
	}
}

func TestCompute_PendingInvoice(t *testing.T) {
	r := Compute(1234.56, nil, DefaultVarianceThresholdPct)
	if r.Status != StatusPendingInvoice {
		t.Errorf("status = %q, want %q", r.Status, StatusPendingInvoice)
	}
	if r.VariancePct != nil {
		t.Errorf("variance should be nil when invoice is nil")
	}
}

func TestCompute_OK_WithinThreshold(t *testing.T) {
	invoice := 1000.0
	plate := 1040.0 // +4% relative to invoice
	r := Compute(plate, &invoice, 5.0)
	if r.Status != StatusOK {
		t.Errorf("status = %q, want %q (variance ≈ 4%%)", r.Status, StatusOK)
	}
	if r.VariancePct == nil {
		t.Fatal("variance should be non-nil")
	}
	if math.Abs(*r.VariancePct-4.0) > 0.0001 {
		t.Errorf("variance_pct = %v, want 4.0", *r.VariancePct)
	}
}

func TestCompute_Investigate_OverThreshold(t *testing.T) {
	invoice := 1000.0
	plate := 1060.0 // +6%
	r := Compute(plate, &invoice, 5.0)
	if r.Status != StatusInvestigate {
		t.Errorf("status = %q, want %q (variance ≈ 6%%)", r.Status, StatusInvestigate)
	}
}

func TestCompute_NegativeVariance_AlsoInvestigates(t *testing.T) {
	invoice := 1000.0
	plate := 900.0 // -10%
	r := Compute(plate, &invoice, 5.0)
	if r.Status != StatusInvestigate {
		t.Errorf("status = %q, want %q (|variance| ≈ 10%%)", r.Status, StatusInvestigate)
	}
	if r.VariancePct == nil || *r.VariancePct >= 0 {
		t.Errorf("variance_pct should be negative, got %v", r.VariancePct)
	}
}

func TestCompute_ZeroInvoice_PlateNonZero(t *testing.T) {
	// Edge case: invoice is exactly $0 but Plate's ledger has cost. This
	// should NOT divide by zero — the floor keeps the math sensible and
	// surfaces an obvious investigate signal.
	invoice := 0.0
	plate := 50.0
	r := Compute(plate, &invoice, 5.0)
	if r.Status != StatusInvestigate {
		t.Errorf("status = %q, want %q (plate cost with $0 invoice)", r.Status, StatusInvestigate)
	}
	if r.VariancePct == nil {
		t.Fatal("variance should be non-nil even with $0 invoice")
	}
	if math.IsInf(*r.VariancePct, 0) || math.IsNaN(*r.VariancePct) {
		t.Errorf("variance_pct should be finite, got %v", *r.VariancePct)
	}
}

func TestCompute_ZeroInvoice_PlateZero(t *testing.T) {
	// Both zero — no discrepancy.
	invoice := 0.0
	plate := 0.0
	r := Compute(plate, &invoice, 5.0)
	if r.Status != StatusOK {
		t.Errorf("status = %q, want %q (both zero)", r.Status, StatusOK)
	}
	if r.VariancePct == nil || *r.VariancePct != 0.0 {
		t.Errorf("variance_pct = %v, want 0", r.VariancePct)
	}
}

func TestBuildRows_MatchesInvoices(t *testing.T) {
	month := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	rollups := []PlateRollup{
		{Provider: "anthropic", Model: "claude-sonnet-4-6", TotalUSD: 1000, EventCount: 100},
		{Provider: "openai", Model: "gpt-4-turbo", TotalUSD: 500, EventCount: 50},
	}
	invoices := []Invoice{
		{Provider: "anthropic", Model: "claude-sonnet-4-6", AmountUSD: 1010},
	}
	rows, err := BuildRows(month, rollups, invoices, 5.0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}

	// Matched row → ok.
	if rows[0].VarianceStatus != StatusOK {
		t.Errorf("anthropic row status = %q, want %q", rows[0].VarianceStatus, StatusOK)
	}
	if rows[0].ProviderInvoice == nil || *rows[0].ProviderInvoice != 1010 {
		t.Errorf("anthropic row invoice = %v, want 1010", rows[0].ProviderInvoice)
	}

	// Unmatched row → pending_invoice.
	if rows[1].VarianceStatus != StatusPendingInvoice {
		t.Errorf("openai row status = %q, want %q", rows[1].VarianceStatus, StatusPendingInvoice)
	}
	if rows[1].ProviderInvoice != nil {
		t.Errorf("openai row should have nil invoice, got %v", rows[1].ProviderInvoice)
	}
}

func TestBuildRows_RejectsEmptyProviderModel(t *testing.T) {
	month := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	rollups := []PlateRollup{{Provider: "", Model: "claude-sonnet-4-6", TotalUSD: 1000}}
	if _, err := BuildRows(month, rollups, nil, 5.0); err == nil {
		t.Error("expected error for empty provider")
	}
}

func TestBuildRows_RejectsNegativeThreshold(t *testing.T) {
	month := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if _, err := BuildRows(month, nil, nil, -1.0); err == nil {
		t.Error("expected error for negative threshold")
	}
}

func TestBuildRows_NoRollups_EmptyResult(t *testing.T) {
	month := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	rows, err := BuildRows(month, nil, []Invoice{
		// Stray invoice with no matching rollup is silently dropped.
		// We deliberately don't surface "invoice for a model with no Plate
		// activity" as an error — finance imports may include line items
		// for customers in another deployment.
		{Provider: "anthropic", Model: "claude-3", AmountUSD: 100},
	}, 5.0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("expected empty result, got %d rows", len(rows))
	}
}
