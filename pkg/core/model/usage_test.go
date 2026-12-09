package model_test

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

const floatTol = 1e-12

// standardVectorPricing matches Issue #23's Vector A / Vector B rates (USD per 1M tokens).
func standardVectorPricing() *model.Pricing {
	return testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.30, 3.75, 15.0)
}

func assertFloatPtrApprox(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("%s = %v, want nil", label, *got)
		}
		return
	}
	if got == nil {
		t.Fatalf("%s = nil, want %.12f", label, *want)
	}
	if diff := math.Abs(*got - *want); diff > floatTol {
		t.Fatalf("%s = %.12f, want %.12f (diff=%g)", label, *got, *want, diff)
	}
}

func assertCost(t *testing.T, got model.Cost, wantStatus model.CostStatus, wantUSD *float64) {
	t.Helper()
	if got.Status != wantStatus {
		t.Fatalf("Cost.Status = %q, want %q (cost_usd=%v)", got.Status, wantStatus, got.CostUSD)
	}
	if wantStatus == model.CostStatusUnknown && wantUSD != nil {
		t.Fatalf("invalid test expectation: unknown status must expect nil CostUSD")
	}
	assertFloatPtrApprox(t, "Cost.CostUSD", got.CostUSD, wantUSD)
}

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal(%T) error: %v", v, err)
	}
	return string(raw)
}

func TestUsageEnumsAndClone(t *testing.T) {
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

	t.Run("CloneDeepImmutability", func(t *testing.T) {
		t.Parallel()
		rec := testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), standardVectorPricing())
		recCopy := rec.Clone()
		recCopy.Usage.UncachedInputTokens = 999
		*recCopy.Pricing.InputUncachedPer1M = 999
		if rec.Usage.UncachedInputTokens != 2_000 || *rec.Pricing.InputUncachedPer1M != 3.0 {
			t.Fatalf("UsageRecord.Clone() mutated original: %#v", rec)
		}

		summary := model.SummarizeUsage([]model.UsageRecord{rec})
		sumCopy := summary.Clone()
		*sumCopy.Cost.CostUSD = 999
		*sumCopy.MainCacheHitRate = 0.01
		assertCost(t, summary.Cost, model.CostStatusExact, testkit.Ptr(0.1125))
		assertFloatPtrApprox(t, "MainCacheHitRate", summary.MainCacheHitRate, testkit.Ptr(80_000.0/92_000.0))
	})
}

func TestNormalizeUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  model.RawUsage
		want model.Usage
	}{
		{
			name: "vector_a_no_cache_breakdown_zeroes_cache_buckets",
			raw:  model.RawUsage{InputTokens: 10_000, CacheReadTokens: 500, CacheWriteTokens: 200},
			want: *testkit.UsageNoCache(10_000, 0, 0),
		},
		{
			name: "vector_b_main_anthropic_style_deducts_reasoning",
			raw: model.RawUsage{
				InputTokens: 2_000, CacheReadTokens: 80_000, CacheWriteTokens: 10_000,
				OutputTokens: 3_000, ReasoningTokens: 2_000,
				HasCacheBreakdown: true, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000),
		},
		{
			name: "vector_b_main_openai_style_deducts_cache_and_reasoning",
			raw: model.RawUsage{
				InputTokens: 92_000, CacheReadTokens: 80_000, CacheWriteTokens: 10_000,
				OutputTokens: 3_000, ReasoningTokens: 2_000,
				HasCacheBreakdown: true, InputIncludesCache: true, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000),
		},
		{
			name: "gemini_style_input_includes_cache_output_excludes_reasoning",
			raw: model.RawUsage{
				InputTokens: 10_000, CacheReadTokens: 4_000, OutputTokens: 500, ReasoningTokens: 1_500,
				HasCacheBreakdown: true, InputIncludesCache: true,
			},
			want: *testkit.UsageWithCache(6_000, 4_000, 0, 500, 1_500),
		},
		{
			name: "explicit_zero_cache_hit_preserves_breakdown_flag",
			raw:  model.RawUsage{InputTokens: 10_000, OutputTokens: 400, HasCacheBreakdown: true, InputIncludesCache: true},
			want: *testkit.UsageWithCache(10_000, 0, 0, 400, 0),
		},
		{
			name: "overflowing_deductions_clamp_to_zero",
			raw: model.RawUsage{
				InputTokens: 100, CacheReadTokens: 80, CacheWriteTokens: 50,
				OutputTokens: 100, ReasoningTokens: 150,
				HasCacheBreakdown: true, InputIncludesCache: true, OutputIncludesReasoning: true,
			},
			want: *testkit.UsageWithCache(0, 80, 50, 0, 150),
		},
		{
			name: "negative_raw_values_clamp_to_zero",
			raw:  model.RawUsage{InputTokens: -10, CacheReadTokens: -5, CacheWriteTokens: -2, OutputTokens: -3, ReasoningTokens: -1, HasCacheBreakdown: true},
			want: *testkit.UsageWithCache(0, 0, 0, 0, 0),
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
		wantInput  int64
		wantOutput int64
		wantTotal  int64
		wantHit    *float64
	}{
		{name: "nil_usage", usage: nil},
		{name: "vector_a_unreported_cache_is_nil", usage: testkit.UsageNoCache(10_000, 0, 0), wantInput: 10_000, wantTotal: 10_000},
		{name: "vector_b_main_86_96_percent", usage: testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), wantInput: 92_000, wantOutput: 3_000, wantTotal: 95_000, wantHit: testkit.Ptr(80_000.0 / 92_000.0)},
		{name: "explicit_zero_hit_is_zero", usage: testkit.UsageWithCache(10_000, 0, 0, 500, 0), wantInput: 10_000, wantOutput: 500, wantTotal: 10_500, wantHit: testkit.Ptr(0.0)},
		{name: "cache_write_only_explicit_zero_hit", usage: testkit.UsageWithCache(0, 0, 5_000, 0, 0), wantInput: 5_000, wantTotal: 5_000, wantHit: testkit.Ptr(0.0)},
		{name: "zero_total_input_is_nil_not_nan", usage: testkit.UsageWithCache(0, 0, 0, 200, 0), wantOutput: 200, wantTotal: 200},
		{name: "full_cache_hit", usage: testkit.UsageWithCache(0, 10_000, 0, 0, 0), wantInput: 10_000, wantTotal: 10_000, wantHit: testkit.Ptr(1.0)},
		{name: "invalid_negative_bucket_is_nil", usage: testkit.UsageWithCache(-1, 100, 0, 0, 0), wantInput: 99, wantTotal: 99},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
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
		{name: "reasoning_only_uses_explicit_reasoning_rate", usage: testkit.UsageNoCache(0, 0, 2_000), pricing: &model.Pricing{Source: model.PricingSourceConfigured, ReasoningPer1M: testkit.Ptr(25.0)}, wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.050)},
		{name: "estimated_pricing_source", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: est, wantStatus: model.CostStatusEstimated, wantUSD: testkit.Ptr(0.030)},
		{name: "explicit_zero_rate_yields_exact_zero", usage: testkit.UsageNoCache(10_000, 5_000, 0), pricing: testkit.Pricing(model.PricingSourceConfigured, 0, 0, 0, 0), wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.0)},
		{name: "zero_usage_buckets_allow_missing_rates", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: inputOnly, wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.030)},
		{name: "all_zero_usage_with_valid_pricing_yields_zero", usage: &model.Usage{}, pricing: &model.Pricing{Source: model.PricingSourceEstimated}, wantStatus: model.CostStatusEstimated, wantUSD: testkit.Ptr(0.0)},

		// Unknown / missing / invalid boundaries (Invariant #6).
		{name: "nil_usage", usage: nil, pricing: std, wantStatus: model.CostStatusUnknown},
		{name: "nil_pricing", usage: &model.Usage{}, pricing: nil, wantStatus: model.CostStatusUnknown},
		{name: "invalid_pricing_source", usage: testkit.UsageNoCache(10_000, 0, 0), pricing: testkit.Pricing(model.PricingSource("invalid"), 3, 0.3, 3.75, 15), wantStatus: model.CostStatusUnknown},
		{name: "missing_uncached_input_rate", usage: testkit.UsageNoCache(1, 0, 0), pricing: outputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_cache_read_rate", usage: testkit.UsageWithCache(0, 1, 0, 0, 0), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_cache_write_rate", usage: testkit.UsageWithCache(0, 0, 1, 0, 0), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_output_rate", usage: testkit.UsageNoCache(0, 1, 0), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "missing_reasoning_and_output_rates", usage: testkit.UsageNoCache(0, 0, 1), pricing: inputOnly, wantStatus: model.CostStatusUnknown},
		{name: "explicit_negative_reasoning_rate_no_fallback", usage: testkit.UsageNoCache(0, 0, 100), pricing: testkit.WithReasoningRate(std, -1.0), wantStatus: model.CostStatusUnknown},
		{name: "nan_rate", usage: testkit.UsageNoCache(100, 0, 0), pricing: &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(math.NaN())}, wantStatus: model.CostStatusUnknown},
		{name: "inf_overflow_cost", usage: testkit.UsageNoCache(10_000_000, 0, 0), pricing: &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(math.MaxFloat64)}, wantStatus: model.CostStatusUnknown},
		{name: "negative_usage_tokens", usage: testkit.UsageNoCache(-10, 0, 0), pricing: std, wantStatus: model.CostStatusUnknown},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertCost(t, model.CalculateCost(tc.usage, tc.pricing), tc.wantStatus, tc.wantUSD)
		})
	}
}

func TestSummarizeUsage(t *testing.T) {
	t.Parallel()

	std := standardVectorPricing()
	est := testkit.Pricing(model.PricingSourceEstimated, 3.0, 0.30, 3.75, 15.0)
	mainB := model.NormalizeUsage(model.RawUsage{
		InputTokens: 2_000, CacheReadTokens: 80_000, CacheWriteTokens: 10_000,
		OutputTokens: 3_000, ReasoningTokens: 2_000,
		HasCacheBreakdown: true, OutputIncludesReasoning: true,
	})
	compactionNoCache := testkit.UsageNoCache(20_000, 800, 0)
	compactionWithCache := testkit.UsageWithCache(20_000, 0, 0, 800, 0)
	vectorBTotalNoFlag := model.Usage{UncachedInputTokens: 22_000, CacheReadTokens: 80_000, CacheWriteTokens: 10_000, OutputTokens: 1_800, ReasoningTokens: 2_000}
	vectorBTotalWithFlag := *testkit.UsageWithCache(22_000, 80_000, 10_000, 1_800, 2_000)

	tests := []struct {
		name             string
		records          []model.UsageRecord
		wantUsage        model.Usage
		wantStatus       model.CostStatus
		wantUSD          *float64
		wantKnownUSD     float64
		wantUnknownCount int
		wantMainHit      *float64
	}{
		{
			name: "vector_b_main_plus_compaction",
			records: []model.UsageRecord{
				testkit.UsageRecord(model.UsagePurposeMain, mainB, std),
				testkit.UsageRecord(model.UsagePurposeCompaction, compactionNoCache, std),
			},
			wantUsage: vectorBTotalNoFlag, wantStatus: model.CostStatusExact,
			wantUSD: testkit.Ptr(0.1845), wantKnownUSD: 0.1845, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			name: "vector_b_compaction_with_cache_flag_excluded_from_main_hit_rate",
			records: []model.UsageRecord{
				testkit.UsageRecord(model.UsagePurposeMain, mainB, std),
				testkit.UsageRecord(model.UsagePurposeCompaction, compactionWithCache, std),
			},
			wantUsage: vectorBTotalWithFlag, wantStatus: model.CostStatusExact,
			wantUSD: testkit.Ptr(0.1845), wantKnownUSD: 0.1845, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			name: "multi_main_weighted_hit_rate_ignores_unreported_and_compaction",
			records: []model.UsageRecord{
				testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 8_000, 0, 0, 0), std),
				testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(4_000, 6_000, 0, 0, 0), std),
				testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(50_000, 0, 0), std),
				testkit.UsageRecord(model.UsagePurposeCompaction, testkit.UsageWithCache(0, 10_000, 0, 0, 0), std),
			},
			wantUsage: model.Usage{UncachedInputTokens: 56_000, CacheReadTokens: 24_000}, wantStatus: model.CostStatusExact,
			wantUSD: testkit.Ptr(0.1752), wantKnownUSD: 0.1752, wantMainHit: testkit.Ptr(14_000.0 / 20_000.0),
		},
		{
			name:         "compaction_only_leaves_main_hit_rate_nil",
			records:      []model.UsageRecord{testkit.UsageRecord(model.UsagePurposeCompaction, testkit.UsageWithCache(1_000, 9_000, 0, 0, 0), std)},
			wantUsage:    *testkit.UsageWithCache(1_000, 9_000, 0, 0, 0),
			wantStatus:   model.CostStatusExact,
			wantUSD:      testkit.Ptr(0.0057),
			wantKnownUSD: 0.0057,
		},
		{
			name:         "main_explicit_zero_hit_is_zero_not_nil",
			records:      []model.UsageRecord{testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(10_000, 0, 0, 0, 0), std)},
			wantUsage:    *testkit.UsageWithCache(10_000, 0, 0, 0, 0),
			wantStatus:   model.CostStatusExact,
			wantUSD:      testkit.Ptr(0.030),
			wantKnownUSD: 0.030,
			wantMainHit:  testkit.Ptr(0.0),
		},
		{
			name: "exact_plus_estimated_marks_summary_estimated",
			records: []model.UsageRecord{
				testkit.UsageRecord(model.UsagePurposeMain, mainB, std),
				testkit.UsageRecord(model.UsagePurposeCompaction, compactionNoCache, est),
			},
			wantUsage: vectorBTotalNoFlag, wantStatus: model.CostStatusEstimated,
			wantUSD: testkit.Ptr(0.1845), wantKnownUSD: 0.1845, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			name: "exact_plus_missing_usage_preserves_known_subtotal_and_unknown_count",
			records: []model.UsageRecord{
				testkit.UsageRecord(model.UsagePurposeMain, mainB, std),
				testkit.UsageRecord(model.UsagePurposeCompaction, nil, std),
			},
			wantUsage:  model.Usage{UncachedInputTokens: 2_000, CacheReadTokens: 80_000, CacheWriteTokens: 10_000, OutputTokens: 1_000, ReasoningTokens: 2_000},
			wantStatus: model.CostStatusUnknown, wantKnownUSD: 0.1125, wantUnknownCount: 1, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			name: "estimated_plus_missing_rate_preserves_known_subtotal_and_unknown_count",
			records: []model.UsageRecord{
				testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(10_000, 0, 0), est),
				testkit.UsageRecord(model.UsagePurposeCompaction, testkit.UsageNoCache(10_000, 0, 0), &model.Pricing{Source: model.PricingSourceConfigured}),
			},
			wantUsage:  model.Usage{UncachedInputTokens: 20_000},
			wantStatus: model.CostStatusUnknown, wantKnownUSD: 0.030, wantUnknownCount: 1,
		},
		{
			name: "all_unknown_and_negative_usage_do_not_corrupt_totals",
			records: []model.UsageRecord{
				testkit.UsageRecord(model.UsagePurposeMain, nil, std),
				testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(-100, 500, 0, 0, 0), std),
			},
			wantStatus: model.CostStatusUnknown, wantUnknownCount: 2,
		},
		{
			name:       "empty_records_yields_exact_zero_and_nil_hit_rate",
			wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.0),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := model.SummarizeUsage(tc.records)
			if got.CallCount != len(tc.records) {
				t.Errorf("CallCount = %d, want %d", got.CallCount, len(tc.records))
			}
			if !reflect.DeepEqual(got.Usage, tc.wantUsage) {
				t.Errorf("Usage = %#v, want %#v", got.Usage, tc.wantUsage)
			}
			assertCost(t, got.Cost, tc.wantStatus, tc.wantUSD)
			if diff := math.Abs(got.KnownCostUSD - tc.wantKnownUSD); diff > floatTol {
				t.Errorf("KnownCostUSD = %.12f, want %.12f (diff=%g)", got.KnownCostUSD, tc.wantKnownUSD, diff)
			}
			if got.UnknownCostCount != tc.wantUnknownCount {
				t.Errorf("UnknownCostCount = %d, want %d", got.UnknownCostCount, tc.wantUnknownCount)
			}
			assertFloatPtrApprox(t, "MainCacheHitRate", got.MainCacheHitRate, tc.wantMainHit)
		})
	}
}

// TestInvariant6_UnknownCostIsNullAndUnreportedCacheIsNil locks down Issue #5 §3.2 Invariant #6:
// unknown cost serializes as JSON null (never 0) and unreported cache hit rate serializes as null (never 0%).
func TestInvariant6_UnknownCostIsNullAndUnreportedCacheIsNil(t *testing.T) {
	t.Parallel()

	std := standardVectorPricing()
	unknownCost := model.CalculateCost(nil, std)
	zeroCost := model.CalculateCost(testkit.UsageNoCache(1_000, 0, 0), testkit.Pricing(model.PricingSourceConfigured, 0, 0, 0, 0))
	unreportedSummary := model.SummarizeUsage([]model.UsageRecord{
		testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(10_000, 0, 0), std),
	})
	zeroHitSummary := model.SummarizeUsage([]model.UsageRecord{
		testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(10_000, 0, 0, 0, 0), std),
	})
	partialSummary := model.SummarizeUsage([]model.UsageRecord{
		testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), std),
		testkit.UsageRecord(model.UsagePurposeCompaction, nil, std),
	})

	wireChecks := []struct {
		name     string
		val      any
		contains string
	}{
		{name: "unknown_cost_null", val: unknownCost, contains: `{"cost_usd":null,"status":"unknown"}`},
		{name: "explicit_zero_cost", val: zeroCost, contains: `{"cost_usd":0,"status":"exact"}`},
		{name: "unreported_hit_rate_null", val: unreportedSummary, contains: `"main_cache_hit_rate":null`},
		{name: "explicit_zero_hit_rate", val: zeroHitSummary, contains: `"main_cache_hit_rate":0`},
		{name: "partial_summary_null_total_cost", val: partialSummary, contains: `"cost":{"cost_usd":null,"status":"unknown"}`},
	}
	for _, tc := range wireChecks {
		if raw := mustMarshalJSON(t, tc.val); !strings.Contains(raw, tc.contains) {
			t.Errorf("%s: JSON = %s, want substring %s", tc.name, raw, tc.contains)
		}
	}

	testkit.AssertJSONRoundtrip(t, unknownCost)
	testkit.AssertJSONRoundtrip(t, zeroCost)
	testkit.AssertJSONRoundtrip(t, testkit.UsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), std))
	testkit.AssertJSONRoundtrip(t, unreportedSummary)
	testkit.AssertJSONRoundtrip(t, zeroHitSummary)
	testkit.AssertJSONRoundtrip(t, partialSummary)
}
