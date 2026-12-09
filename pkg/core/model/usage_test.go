package model_test

import (
	"math"
	"reflect"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

const floatTol = 1e-12

// standardVectorPricing matches Issue #23's Vector A / Vector B rates (USD per 1M tokens).
func standardVectorPricing() *model.Pricing {
	return testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.30, 3.75, 15.0)
}

func assertFloatApprox(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.IsNaN(got) || math.IsInf(got, 0) || math.Abs(got-want) > floatTol {
		t.Errorf("%s = %v, want %.12f (tol=%g)", label, got, want, floatTol)
	}
}

func assertFloatPtrApprox(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("%s = %v, want nil", label, *got)
		}
		return
	}
	if got == nil {
		t.Errorf("%s = nil, want %.12f", label, *want)
		return
	}
	assertFloatApprox(t, label, *got, *want)
}

func assertCost(t *testing.T, got model.Cost, wantStatus model.CostStatus, wantUSD *float64) {
	t.Helper()
	if got.Status != wantStatus {
		t.Errorf("Cost.Status = %q, want %q (cost_usd=%v)", got.Status, wantStatus, got.CostUSD)
	}
	if !got.IsValid() {
		t.Errorf("Cost.IsValid() = false for %#v", got)
	}
	if wantStatus == model.CostStatusUnknown && wantUSD != nil {
		t.Fatalf("invalid test expectation: unknown status must expect nil CostUSD")
	}
	assertFloatPtrApprox(t, "Cost.CostUSD", got.CostUSD, wantUSD)
}

func TestUsageEnumsAndValidity(t *testing.T) {
	t.Parallel()

	assertEnumValidity(t, "CostStatus",
		[]model.CostStatus{model.CostStatusExact, model.CostStatusEstimated, model.CostStatusUnknown},
		[]model.CostStatus{"", "EXACT", "partial"},
		model.CostStatus.IsValid,
	)
	assertEnumValidity(t, "UsagePurpose",
		[]model.UsagePurpose{model.UsagePurposeMain, model.UsagePurposeCompaction},
		[]model.UsagePurpose{"", "MAIN", "summary"},
		model.UsagePurpose.IsValid,
	)

	costCases := []struct {
		name string
		cost model.Cost
		want bool
	}{
		{name: "exact_positive", cost: model.Cost{CostUSD: testkit.Ptr(0.03), Status: model.CostStatusExact}, want: true},
		{name: "exact_zero", cost: model.Cost{CostUSD: testkit.Ptr(0.0), Status: model.CostStatusExact}, want: true},
		{name: "estimated", cost: model.Cost{CostUSD: testkit.Ptr(0.1), Status: model.CostStatusEstimated}, want: true},
		{name: "unknown_nil", cost: model.Cost{Status: model.CostStatusUnknown}, want: true},
		{name: "unknown_with_usd_invalid", cost: model.Cost{CostUSD: testkit.Ptr(0.0), Status: model.CostStatusUnknown}, want: false},
		{name: "exact_nil_usd_invalid", cost: model.Cost{Status: model.CostStatusExact}, want: false},
		{name: "exact_negative_invalid", cost: model.Cost{CostUSD: testkit.Ptr(-0.01), Status: model.CostStatusExact}, want: false},
		{name: "exact_nan_invalid", cost: model.Cost{CostUSD: testkit.Ptr(math.NaN()), Status: model.CostStatusExact}, want: false},
		{name: "exact_inf_invalid", cost: model.Cost{CostUSD: testkit.Ptr(math.Inf(1)), Status: model.CostStatusExact}, want: false},
		{name: "empty_status_invalid", cost: model.Cost{}, want: false},
	}
	for _, tc := range costCases {
		if got := tc.cost.IsValid(); got != tc.want {
			t.Errorf("Cost(%s).IsValid() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestUsageCloneImmutability(t *testing.T) {
	t.Parallel()

	// Zero / nil pointer fields must clone cleanly without dereferencing nil.
	if cp := (model.Cost{Status: model.CostStatusUnknown}).Clone(); cp.CostUSD != nil || cp.Status != model.CostStatusUnknown {
		t.Fatalf("nil Cost.Clone() = %#v", cp)
	}
	if cp := (model.UsageRecord{Purpose: model.UsagePurposeMain}).Clone(); cp.Usage != nil || cp.Cost.CostUSD != nil {
		t.Fatalf("nil UsageRecord.Clone() = %#v", cp)
	}
	if cp := (model.UsageSummary{}).Clone(); cp.Cost.CostUSD != nil || cp.MainCacheHitRate != nil {
		t.Fatalf("zero UsageSummary.Clone() = %#v", cp)
	}

	// Non-nil fields must be deep-copied so mutations never alias originals.
	u := testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000)
	rec := model.NewUsageRecord(model.UsagePurposeMain, u, standardVectorPricing())
	u.UncachedInputTokens = 12345 // NewUsageRecord must snapshot its own copy
	if rec.Usage.UncachedInputTokens != 2_000 {
		t.Fatalf("NewUsageRecord aliased caller usage: %#v", rec.Usage)
	}

	recCopy := rec.Clone()
	recCopy.Usage.UncachedInputTokens = 999
	*recCopy.Cost.CostUSD = 999
	if rec.Usage.UncachedInputTokens != 2_000 {
		t.Fatalf("UsageRecord.Clone() mutated original usage: %#v", rec)
	}
	assertCost(t, rec.Cost, model.CostStatusExact, testkit.Ptr(0.1125))

	summary := model.SummarizeUsage([]model.UsageRecord{rec})
	sumCopy := summary.Clone()
	*sumCopy.Cost.CostUSD = 999
	*sumCopy.MainCacheHitRate = 0.01
	assertCost(t, summary.Cost, model.CostStatusExact, testkit.Ptr(0.1125))
	assertFloatPtrApprox(t, "MainCacheHitRate", summary.MainCacheHitRate, testkit.Ptr(80_000.0/92_000.0))
}

func TestNormalizeUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  model.RawUsage
		want model.Usage
	}{
		{
			name: "vector_a_unreported_cache_breakdown",
			raw:  model.RawUsage{InputTokens: 10_000},
			want: *testkit.UsageNoCache(10_000, 0, 0),
		},
		{
			name: "unreported_cache_still_deducts_reasoning_and_preserves_input",
			raw: model.RawUsage{
				InputTokens: 10_000, OutputTokens: 3_000, ReasoningTokens: 2_000,
				InputIncludesCache: true, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageNoCache(10_000, 1_000, 2_000),
		},
		{
			name: "vector_b_main_input_excludes_cache_output_includes_reasoning",
			raw: model.RawUsage{
				InputTokens: 2_000, CacheReadTokens: testkit.Ptr(int64(80_000)), CacheWriteTokens: testkit.Ptr(int64(10_000)),
				OutputTokens: 3_000, ReasoningTokens: 2_000, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000),
		},
		{
			name: "vector_b_main_openai_style_deducts_cache_and_reasoning",
			raw: model.RawUsage{
				InputTokens: 92_000, CacheReadTokens: testkit.Ptr(int64(80_000)), CacheWriteTokens: testkit.Ptr(int64(10_000)),
				OutputTokens: 3_000, ReasoningTokens: 2_000, InputIncludesCache: true, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000),
		},
		{
			name: "gemini_style_input_includes_cache_output_excludes_reasoning",
			raw: model.RawUsage{
				InputTokens: 10_000, CacheReadTokens: testkit.Ptr(int64(4_000)),
				OutputTokens: 500, ReasoningTokens: 1_500, InputIncludesCache: true,
			},
			want: *testkit.UsageWithCache(6_000, 4_000, 0, 500, 1_500),
		},
		{
			name: "explicit_zero_cache_hit_marks_breakdown_reported",
			raw:  model.RawUsage{InputTokens: 10_000, CacheReadTokens: testkit.Ptr(int64(0)), OutputTokens: 400, InputIncludesCache: true},
			want: *testkit.UsageWithCache(10_000, 0, 0, 400, 0),
		},
		{
			name: "cache_write_only_marks_breakdown_reported",
			raw:  model.RawUsage{InputTokens: 2_000, CacheWriteTokens: testkit.Ptr(int64(5_000))},
			want: *testkit.UsageWithCache(2_000, 0, 5_000, 0, 0),
		},
		{
			name: "overflowing_deductions_and_maxint64_clamp_without_wrap",
			raw: model.RawUsage{
				InputTokens: 100, CacheReadTokens: testkit.Ptr(int64(math.MaxInt64)), CacheWriteTokens: testkit.Ptr(int64(10)),
				OutputTokens: 100, ReasoningTokens: 150, InputIncludesCache: true, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageWithCache(0, math.MaxInt64, 10, 0, 150),
		},
		{
			name: "negative_cache_and_reasoning_clamped_before_subtraction",
			raw: model.RawUsage{
				InputTokens: 100, CacheReadTokens: testkit.Ptr(int64(-20)), CacheWriteTokens: testkit.Ptr(int64(-5)),
				OutputTokens: 50, ReasoningTokens: -10, InputIncludesCache: true, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageWithCache(100, 0, 0, 50, 0),
		},
		{
			name: "negative_input_and_output_clamped_to_zero",
			raw:  model.RawUsage{InputTokens: -10, OutputTokens: -3},
			want: *testkit.UsageNoCache(0, 0, 0),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := model.NormalizeUsage(tc.raw)
			if got == nil || !reflect.DeepEqual(*got, tc.want) {
				t.Fatalf("NormalizeUsage() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestUsageTotalsAndCacheHitRate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		usage      *model.Usage
		wantValid  bool
		wantInput  int64
		wantOutput int64
		wantTotal  int64
		wantHit    *float64
	}{
		{name: "nil_usage", usage: nil},
		{name: "vector_a_unreported_cache_is_nil", usage: testkit.UsageNoCache(10_000, 0, 0), wantValid: true, wantInput: 10_000, wantTotal: 10_000},
		{name: "vector_b_main_86_96_percent", usage: testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), wantValid: true, wantInput: 92_000, wantOutput: 3_000, wantTotal: 95_000, wantHit: testkit.Ptr(80_000.0 / 92_000.0)},
		{name: "explicit_zero_hit_is_zero", usage: testkit.UsageWithCache(10_000, 0, 0, 500, 0), wantValid: true, wantInput: 10_000, wantOutput: 500, wantTotal: 10_500, wantHit: testkit.Ptr(0.0)},
		{name: "cache_write_only_explicit_zero_hit", usage: testkit.UsageWithCache(0, 0, 5_000, 0, 0), wantValid: true, wantInput: 5_000, wantTotal: 5_000, wantHit: testkit.Ptr(0.0)},
		{name: "zero_total_input_is_nil_not_nan", usage: testkit.UsageWithCache(0, 0, 0, 200, 0), wantValid: true, wantOutput: 200, wantTotal: 200},
		{name: "full_cache_hit", usage: testkit.UsageWithCache(0, 10_000, 0, 0, 0), wantValid: true, wantInput: 10_000, wantTotal: 10_000, wantHit: testkit.Ptr(1.0)},
		{name: "maxint64_buckets_saturate_and_stay_in_unit_interval", usage: testkit.UsageWithCache(math.MaxInt64, math.MaxInt64, 100, math.MaxInt64, 100), wantValid: true, wantInput: math.MaxInt64, wantOutput: math.MaxInt64, wantTotal: math.MaxInt64, wantHit: testkit.Ptr(0.5)},
		{name: "invalid_negative_cache_read", usage: testkit.UsageWithCache(100, -1, 0, 0, 0)},
		{name: "invalid_no_cache_flag_with_nonzero_cache_read", usage: &model.Usage{UncachedInputTokens: 2_000, CacheReadTokens: 80_000, HasCacheBreakdown: false}},
		{name: "invalid_no_cache_flag_with_nonzero_cache_write", usage: &model.Usage{UncachedInputTokens: 2_000, CacheWriteTokens: 10_000, HasCacheBreakdown: false}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.usage.IsValid(); got != tc.wantValid {
				t.Errorf("IsValid() = %v, want %v", got, tc.wantValid)
			}
			if got := tc.usage.TotalInput(); got != tc.wantInput {
				t.Errorf("TotalInput() = %d, want %d", got, tc.wantInput)
			}
			if got := tc.usage.TotalOutput(); got != tc.wantOutput {
				t.Errorf("TotalOutput() = %d, want %d", got, tc.wantOutput)
			}
			if got := tc.usage.TotalTokens(); got != tc.wantTotal {
				t.Errorf("TotalTokens() = %d, want %d", got, tc.wantTotal)
			}
			assertFloatPtrApprox(t, "CacheHitRate()", tc.usage.CacheHitRate(), tc.wantHit)
		})
	}
}

func TestCalculateCost(t *testing.T) {
	t.Parallel()

	std := standardVectorPricing()
	est := testkit.Pricing(model.PricingSourceEstimated, 3.0, 0.30, 3.75, 15.0)
	inputOnly := &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(3.0)}
	outputOnly := &model.Pricing{Source: model.PricingSourceConfigured, OutputPer1M: testkit.Ptr(15.0)}

	tests := []struct {
		name       string
		usage      *model.Usage
		pricing    *model.Pricing
		wantStatus model.CostStatus
		wantUSD    *float64
	}{
		// Standard vectors & valid pricing modes.
		{name: "vector_a_no_cache_stays_exact", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: std, wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.030)},
		{name: "vector_b_main_reasoning_falls_back_to_output", usage: testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), pricing: std, wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.1125)},
		{name: "vector_b_compaction", usage: testkit.UsageNoCache(20_000, 800, 0), pricing: std, wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.0720)},
		{name: "explicit_reasoning_rate_overrides_output", usage: testkit.UsageNoCache(0, 1_000, 2_000), pricing: testkit.WithReasoningRate(std, 25.0), wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.065)},
		{name: "explicit_zero_reasoning_rate_does_not_fallback", usage: testkit.UsageNoCache(0, 1_000, 2_000), pricing: testkit.WithReasoningRate(std, 0.0), wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.015)},
		{name: "reasoning_only_uses_explicit_reasoning_rate", usage: testkit.UsageNoCache(0, 0, 2_000), pricing: &model.Pricing{Source: model.PricingSourceConfigured, ReasoningPer1M: testkit.Ptr(25.0)}, wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.050)},
		{name: "estimated_pricing_source", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: est, wantStatus: model.CostStatusEstimated, wantUSD: testkit.Ptr(0.030)},
		{name: "explicit_zero_rate_yields_exact_zero", usage: testkit.UsageNoCache(10_000, 5_000, 0), pricing: testkit.Pricing(model.PricingSourceConfigured, 0, 0, 0, 0), wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.0)},
		{name: "zero_usage_buckets_allow_nil_rates", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: inputOnly, wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.030)},
		{name: "all_zero_usage_with_valid_pricing_yields_zero", usage: &model.Usage{}, pricing: &model.Pricing{Source: model.PricingSourceEstimated}, wantStatus: model.CostStatusEstimated, wantUSD: testkit.Ptr(0.0)},

		// Unknown / missing / invalid boundaries (Invariant #6).
		{name: "nil_usage", usage: nil, pricing: std, wantStatus: model.CostStatusUnknown},
		{name: "nil_pricing", usage: &model.Usage{}, pricing: nil, wantStatus: model.CostStatusUnknown},
		{name: "empty_pricing_source", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: testkit.Pricing("", 3, 0.3, 3.75, 15), wantStatus: model.CostStatusUnknown},
		{name: "invalid_pricing_source", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: testkit.Pricing("invalid", 3, 0.3, 3.75, 15), wantStatus: model.CostStatusUnknown},
		{name: "missing_uncached_input_rate", usage: testkit.UsageNoCache(1, 0, 0), pricing: outputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_cache_read_rate", usage: testkit.UsageWithCache(0, 1, 0, 0, 0), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_cache_write_rate", usage: testkit.UsageWithCache(0, 0, 1, 0, 0), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_output_rate", usage: testkit.UsageNoCache(0, 1, 0), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_reasoning_and_output_rates", usage: testkit.UsageNoCache(0, 0, 1), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "corrupted_negative_rate_on_unused_bucket", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(3.0), OutputPer1M: testkit.Ptr(-15.0)}, wantStatus: model.CostStatusUnknown},
		{name: "explicit_negative_reasoning_rate_no_fallback", usage: testkit.UsageNoCache(0, 0, 100), pricing: testkit.WithReasoningRate(std, -1.0), wantStatus: model.CostStatusUnknown},
		{name: "nan_rate", usage: testkit.UsageNoCache(100, 0, 0), pricing: &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(math.NaN())}, wantStatus: model.CostStatusUnknown},
		{name: "pos_inf_rate", usage: testkit.UsageNoCache(100, 0, 0), pricing: &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(math.Inf(1))}, wantStatus: model.CostStatusUnknown},
		{name: "neg_inf_rate", usage: testkit.UsageNoCache(100, 0, 0), pricing: &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(math.Inf(-1))}, wantStatus: model.CostStatusUnknown},
		{name: "inf_overflow_cost", usage: testkit.UsageNoCache(10_000_000, 0, 0), pricing: &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(math.MaxFloat64)}, wantStatus: model.CostStatusUnknown},
		{name: "negative_uncached_input", usage: testkit.UsageNoCache(-1, 0, 0), pricing: std, wantStatus: model.CostStatusUnknown},
		{name: "negative_cache_read", usage: testkit.UsageWithCache(0, -1, 0, 0, 0), pricing: std, wantStatus: model.CostStatusUnknown},
		{name: "negative_cache_write", usage: testkit.UsageWithCache(0, 0, -1, 0, 0), pricing: std, wantStatus: model.CostStatusUnknown},
		{name: "negative_output", usage: testkit.UsageNoCache(0, -1, 0), pricing: std, wantStatus: model.CostStatusUnknown},
		{name: "negative_reasoning", usage: testkit.UsageNoCache(0, 0, -1), pricing: std, wantStatus: model.CostStatusUnknown},
		{name: "split_brain_no_cache_flag_with_cache_tokens", usage: &model.Usage{UncachedInputTokens: 2_000, CacheReadTokens: 80_000, HasCacheBreakdown: false}, pricing: std, wantStatus: model.CostStatusUnknown},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			usageBefore := tc.usage.Clone()
			pricingBefore := tc.pricing.Clone()

			assertCost(t, model.CalculateCost(tc.usage, tc.pricing), tc.wantStatus, tc.wantUSD)

			// Pure function must never mutate caller inputs.
			if !reflect.DeepEqual(tc.usage, usageBefore) {
				t.Errorf("CalculateCost mutated usage input")
			}
			if tc.name != "nan_rate" && !reflect.DeepEqual(tc.pricing, pricingBefore) {
				t.Errorf("CalculateCost mutated pricing input")
			}
		})
	}
}
