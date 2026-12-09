package model_test

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

func assertSummary(t *testing.T, got model.UsageSummary, wantTokens model.TokenTotals, wantStatus model.CostStatus, wantUSD *float64, wantKnownUSD float64, wantUnknownCount, wantCalls int, wantMainRead, wantMainInput int64, wantMainHit *float64) {
	t.Helper()
	if got.CallCount != wantCalls {
		t.Errorf("CallCount = %d, want %d", got.CallCount, wantCalls)
	}
	if !reflect.DeepEqual(got.Tokens, wantTokens) {
		t.Errorf("Tokens = %#v, want %#v", got.Tokens, wantTokens)
	}
	assertCost(t, got.Cost, wantStatus, wantUSD)
	assertFloatApprox(t, "KnownCostUSD", got.KnownCostUSD, wantKnownUSD)
	if got.UnknownCostCount != wantUnknownCount {
		t.Errorf("UnknownCostCount = %d, want %d", got.UnknownCostCount, wantUnknownCount)
	}
	if got.MainCacheReadTokens != wantMainRead || got.MainCacheInputTokens != wantMainInput {
		t.Errorf("MainCache = (%d/%d), want (%d/%d)", got.MainCacheReadTokens, got.MainCacheInputTokens, wantMainRead, wantMainInput)
	}
	assertFloatPtrApprox(t, "MainCacheHitRate", got.MainCacheHitRate, wantMainHit)
}

func TestTokenTotals(t *testing.T) {
	t.Parallel()

	tot := model.TokenTotals{
		UncachedInputTokens: 22_000, CacheReadTokens: 80_000, CacheWriteTokens: 10_000,
		OutputTokens: 1_800, ReasoningTokens: 2_000,
	}
	if tot.TotalInput() != 112_000 || tot.TotalOutput() != 3_800 || tot.TotalTokens() != 115_800 {
		t.Fatalf("TokenTotals sums = (%d, %d, %d), want (112000, 3800, 115800)", tot.TotalInput(), tot.TotalOutput(), tot.TotalTokens())
	}
	sat := model.TokenTotals{UncachedInputTokens: math.MaxInt64, CacheReadTokens: 10, OutputTokens: math.MaxInt64, ReasoningTokens: 10}
	if sat.TotalInput() != math.MaxInt64 || sat.TotalOutput() != math.MaxInt64 || sat.TotalTokens() != math.MaxInt64 {
		t.Fatalf("TokenTotals saturation failed: (%d, %d, %d)", sat.TotalInput(), sat.TotalOutput(), sat.TotalTokens())
	}
}

func TestSummarizeUsage(t *testing.T) {
	t.Parallel()

	std := standardVectorPricing()
	est := testkit.Pricing(model.PricingSourceEstimated, 3.0, 0.30, 3.75, 15.0)
	mainB := model.NormalizeUsage(model.RawUsage{
		InputTokens: 2_000, CacheReadTokens: testkit.Ptr(int64(80_000)), CacheWriteTokens: testkit.Ptr(int64(10_000)),
		OutputTokens: 3_000, ReasoningTokens: 2_000, OutputIncludesReasoning: true,
	})
	compactionNoCache := testkit.UsageNoCache(20_000, 800, 0)
	compactionWithCache := testkit.UsageWithCache(20_000, 0, 0, 800, 0)
	vectorBTokens := model.TokenTotals{
		UncachedInputTokens: 22_000, CacheReadTokens: 80_000, CacheWriteTokens: 10_000,
		OutputTokens: 1_800, ReasoningTokens: 2_000,
	}

	tests := []struct {
		name             string
		records          []model.UsageRecord
		wantTokens       model.TokenTotals
		wantStatus       model.CostStatus
		wantUSD          *float64
		wantKnownUSD     float64
		wantUnknownCount int
		wantMainRead     int64
		wantMainInput    int64
		wantMainHit      *float64
	}{
		{
			name: "vector_b_main_plus_compaction",
			records: []model.UsageRecord{
				model.NewUsageRecord(model.UsagePurposeMain, mainB, std),
				model.NewUsageRecord(model.UsagePurposeCompaction, compactionNoCache, std),
			},
			wantTokens: vectorBTokens, wantStatus: model.CostStatusExact,
			wantUSD: testkit.Ptr(0.1845), wantKnownUSD: 0.1845,
			wantMainRead: 80_000, wantMainInput: 92_000, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			name: "vector_b_compaction_with_cache_flag_excluded_from_main_hit_rate",
			records: []model.UsageRecord{
				model.NewUsageRecord(model.UsagePurposeMain, mainB, std),
				model.NewUsageRecord(model.UsagePurposeCompaction, compactionWithCache, std),
			},
			wantTokens: vectorBTokens, wantStatus: model.CostStatusExact,
			wantUSD: testkit.Ptr(0.1845), wantKnownUSD: 0.1845,
			wantMainRead: 80_000, wantMainInput: 92_000, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			// Unequal denominators (10k @ 80% vs 40k @ 25%): token-weighted = 18k/50k = 0.36 (unweighted = 0.525).
			name: "multi_main_unequal_denominators_weighted_and_excludes_non_main",
			records: []model.UsageRecord{
				model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 8_000, 0, 100, 500), std),
				model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(20_000, 10_000, 10_000, 200, 1_500), std),
				model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(50_000, 0, 0), std),
				model.NewUsageRecord(model.UsagePurposeCompaction, testkit.UsageWithCache(0, 10_000, 2_000, 0, 0), std),
				model.NewUsageRecord(model.UsagePurpose(""), testkit.UsageWithCache(0, 5_000, 0, 0, 0), std),
				model.NewUsageRecord(model.UsagePurpose("dream"), testkit.UsageWithCache(0, 5_000, 0, 0, 0), std),
			},
			wantTokens: model.TokenTotals{UncachedInputTokens: 72_000, CacheReadTokens: 38_000, CacheWriteTokens: 12_000, OutputTokens: 300, ReasoningTokens: 2_000},
			wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.3069), wantKnownUSD: 0.3069,
			wantMainRead: 18_000, wantMainInput: 50_000, wantMainHit: testkit.Ptr(18_000.0 / 50_000.0),
		},
		{
			name:       "estimated_before_exact_still_latches_estimated",
			records:    []model.UsageRecord{model.NewUsageRecord(model.UsagePurposeCompaction, compactionNoCache, est), model.NewUsageRecord(model.UsagePurposeMain, mainB, std)},
			wantTokens: vectorBTokens, wantStatus: model.CostStatusEstimated,
			wantUSD: testkit.Ptr(0.1845), wantKnownUSD: 0.1845,
			wantMainRead: 80_000, wantMainInput: 92_000, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			name: "unknown_first_still_accumulates_subsequent_exact_and_estimated",
			records: []model.UsageRecord{
				model.NewUsageRecord(model.UsagePurposeCompaction, nil, std),
				model.NewUsageRecord(model.UsagePurposeMain, mainB, std),
				model.NewUsageRecord(model.UsagePurposeCompaction, compactionNoCache, est),
			},
			wantTokens: vectorBTokens, wantStatus: model.CostStatusUnknown,
			wantKnownUSD: 0.1845, wantUnknownCount: 1,
			wantMainRead: 80_000, wantMainInput: 92_000, wantMainHit: testkit.Ptr(80_000.0 / 92_000.0),
		},
		{
			name:       "unpriced_main_call_still_tracks_main_cache_hit_rate",
			records:    []model.UsageRecord{model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 8_000, 0, 0, 0), nil)},
			wantTokens: model.TokenTotals{UncachedInputTokens: 2_000, CacheReadTokens: 8_000},
			wantStatus: model.CostStatusUnknown, wantUnknownCount: 1,
			wantMainRead: 8_000, wantMainInput: 10_000, wantMainHit: testkit.Ptr(0.8),
		},
		{
			name:       "zero_input_main_with_cache_breakdown_keeps_hit_rate_nil",
			records:    []model.UsageRecord{model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(0, 0, 0, 200, 0), std)},
			wantTokens: model.TokenTotals{OutputTokens: 200},
			wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.003), wantKnownUSD: 0.003,
		},
		{
			name:       "main_explicit_zero_hit_is_zero_not_nil",
			records:    []model.UsageRecord{model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(10_000, 0, 0, 0, 0), std)},
			wantTokens: model.TokenTotals{UncachedInputTokens: 10_000},
			wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.030), wantKnownUSD: 0.030,
			wantMainRead: 0, wantMainInput: 10_000, wantMainHit: testkit.Ptr(0.0),
		},
		{
			// Historical M6 span aggregation: frozen Cost without live *Pricing, plus malformed Cost guards.
			name: "frozen_cost_and_malformed_record_guards",
			records: []model.UsageRecord{
				{Purpose: model.UsagePurposeMain, Usage: testkit.UsageWithCache(2_000, 8_000, 0, 0, 0), Cost: model.Cost{CostUSD: testkit.Ptr(0.042), Status: model.CostStatusExact}},
				{Purpose: model.UsagePurposeMain, Usage: nil, Cost: model.Cost{CostUSD: testkit.Ptr(0.05), Status: model.CostStatusExact}},                                      // Usage nil -> must be unknown
				{Purpose: model.UsagePurposeMain, Usage: testkit.UsageNoCache(1_000, 0, 0), Cost: model.Cost{Status: model.CostStatusExact}},                                    // nil USD -> must be unknown
				{Purpose: model.UsagePurposeMain, Usage: testkit.UsageWithCache(100, -1, 0, 0, 0), Cost: model.Cost{CostUSD: testkit.Ptr(0.01), Status: model.CostStatusExact}}, // invalid usage -> skipped
			},
			wantTokens: model.TokenTotals{UncachedInputTokens: 3_000, CacheReadTokens: 8_000},
			wantStatus: model.CostStatusUnknown, wantKnownUSD: 0.042, wantUnknownCount: 3,
			wantMainRead: 8_000, wantMainInput: 10_000, wantMainHit: testkit.Ptr(0.8),
		},
		{
			name:       "empty_records_is_exact_zero_identity",
			wantStatus: model.CostStatusExact, wantUSD: testkit.Ptr(0.0),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var before []model.UsageRecord
			if tc.records != nil {
				before = make([]model.UsageRecord, len(tc.records))
				for i, r := range tc.records {
					before[i] = r.Clone()
				}
			}

			got := model.SummarizeUsage(tc.records)
			assertSummary(t, got, tc.wantTokens, tc.wantStatus, tc.wantUSD, tc.wantKnownUSD, tc.wantUnknownCount, len(tc.records), tc.wantMainRead, tc.wantMainInput, tc.wantMainHit)

			if !reflect.DeepEqual(tc.records, before) {
				t.Errorf("SummarizeUsage mutated input records")
			}
		})
	}
}

func TestUsageSummaryAddAndMergeMonoid(t *testing.T) {
	t.Parallel()

	std := standardVectorPricing()
	est := testkit.Pricing(model.PricingSourceEstimated, 3.0, 0.30, 3.75, 15.0)
	recs := []model.UsageRecord{
		model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), std),
		model.NewUsageRecord(model.UsagePurposeCompaction, testkit.UsageNoCache(20_000, 800, 0), est),
		model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(10_000, 30_000, 0, 500, 0), std),
	}

	// Zero-value incremental Add (plus nil receiver no-op) must match batch SummarizeUsage.
	(*model.UsageSummary)(nil).Add(recs[0])
	var inc model.UsageSummary
	for _, r := range recs {
		inc.Add(r)
	}
	want := model.SummarizeUsage(recs)
	if !reflect.DeepEqual(inc, want) {
		t.Fatalf("incremental Add mismatch:\n got: %#v\nwant: %#v", inc, want)
	}

	// Simulate M2 SIGKILL crash recovery: persist first 2 steps to JSON, reload, then Merge step 3.
	partA := model.SummarizeUsage(recs[:2])
	raw, err := json.Marshal(partA)
	if err != nil {
		t.Fatalf("json.Marshal(partA) error: %v", err)
	}
	var reloaded model.UsageSummary
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatalf("json.Unmarshal(partA) error: %v", err)
	}
	merged := reloaded.Merge(model.SummarizeUsage(recs[2:]))
	assertSummary(t, merged, want.Tokens, want.Cost.Status, want.Cost.CostUSD, want.KnownCostUSD, want.UnknownCostCount, want.CallCount, want.MainCacheReadTokens, want.MainCacheInputTokens, want.MainCacheHitRate)

	// Identity merges with empty/zero summaries.
	empty := model.NewUsageSummary()
	if got := (model.UsageSummary{}).Merge(model.UsageSummary{}); !reflect.DeepEqual(got, empty) {
		t.Fatalf("zero.Merge(zero) = %#v, want %#v", got, empty)
	}
	if got := empty.Merge(want); !reflect.DeepEqual(got, want) {
		t.Fatalf("empty.Merge(want) = %#v, want %#v", got, want)
	}
	if got := want.Merge(empty); !reflect.DeepEqual(got, want) {
		t.Fatalf("want.Merge(empty) = %#v, want %#v", got, want)
	}

	// Cost float overflow in Add and Merge must stay finite/JSON-serializable and degrade to unknown.
	huge := model.UsageRecord{
		Purpose: model.UsagePurposeMain,
		Usage:   testkit.UsageNoCache(1, 0, 0),
		Cost:    model.Cost{CostUSD: testkit.Ptr(1e308), Status: model.CostStatusExact},
	}
	overAdd := model.SummarizeUsage([]model.UsageRecord{huge, huge})
	assertCost(t, overAdd.Cost, model.CostStatusUnknown, nil)
	assertFloatApprox(t, "overAdd.KnownCostUSD", overAdd.KnownCostUSD, 1e308)
	if overAdd.UnknownCostCount != 1 {
		t.Errorf("overAdd.UnknownCostCount = %d, want 1", overAdd.UnknownCostCount)
	}
	testkit.AssertJSONRoundtrip(t, overAdd)

	singleHuge := model.SummarizeUsage([]model.UsageRecord{huge})
	overMerge := singleHuge.Merge(singleHuge)
	assertCost(t, overMerge.Cost, model.CostStatusUnknown, nil)
	if overMerge.UnknownCostCount != 1 {
		t.Errorf("overMerge.UnknownCostCount = %d, want 1", overMerge.UnknownCostCount)
	}
	testkit.AssertJSONRoundtrip(t, overMerge)

	// Sanitize corrupted persisted summaries during Merge without panicking or producing invalid hit rates.
	corrupt := model.UsageSummary{
		CallCount:            1,
		KnownCostUSD:         -1.0,
		UnknownCostCount:     -2,
		MainCacheReadTokens:  500,
		MainCacheInputTokens: 100, // corrupted: read > input
		Cost:                 model.Cost{CostUSD: testkit.Ptr(0.05), Status: model.CostStatusExact},
	}
	sanitized := corrupt.Merge(empty)
	assertCost(t, sanitized.Cost, model.CostStatusUnknown, nil)
	assertFloatApprox(t, "sanitized.KnownCostUSD", sanitized.KnownCostUSD, 0)
	if sanitized.UnknownCostCount != 1 {
		t.Errorf("sanitized.UnknownCostCount = %d, want 1", sanitized.UnknownCostCount)
	}
	assertFloatPtrApprox(t, "sanitized.MainCacheHitRate", sanitized.MainCacheHitRate, testkit.Ptr(1.0))

	// Corrupted unknown cost with zero UnknownCostCount must normalize UnknownCostCount >= 1.
	corruptUnknown := model.UsageSummary{CallCount: 1, Cost: model.Cost{Status: model.CostStatusUnknown}}
	sanitizedUnknown := corruptUnknown.Merge(empty)
	assertCost(t, sanitizedUnknown.Cost, model.CostStatusUnknown, nil)
	if sanitizedUnknown.UnknownCostCount != 1 {
		t.Errorf("sanitizedUnknown.UnknownCostCount = %d, want 1", sanitizedUnknown.UnknownCostCount)
	}
}

// TestInvariant6_UnknownCostIsNullAndUnreportedCacheIsNil locks down Issue #5 §3.2 Invariant #6:
// unknown cost serializes as explicit JSON null (never 0) and unreported cache hit rate serializes
// as explicit JSON null (never 0%), verified structurally against decoded JSON maps.
func TestInvariant6_UnknownCostIsNullAndUnreportedCacheIsNil(t *testing.T) {
	t.Parallel()

	std := standardVectorPricing()
	decodeMap := func(v any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%T) error: %v", v, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal(%T) error: %v", v, err)
		}
		return m
	}
	assertKey := func(m map[string]any, key string, want any) {
		t.Helper()
		val, ok := m[key]
		if !ok {
			t.Errorf("missing JSON key %q in %v", key, m)
			return
		}
		if !reflect.DeepEqual(val, want) {
			t.Errorf("JSON[%q] = %#v (%T), want %#v (%T)", key, val, val, want, want)
		}
	}

	unknownCost := model.CalculateCost(nil, std)
	mUnknown := decodeMap(unknownCost)
	assertKey(mUnknown, "cost_usd", nil)
	assertKey(mUnknown, "status", "unknown")

	zeroCost := model.CalculateCost(testkit.UsageNoCache(1_000, 0, 0), testkit.Pricing(model.PricingSourceConfigured, 0, 0, 0, 0))
	mZero := decodeMap(zeroCost)
	assertKey(mZero, "cost_usd", float64(0))
	assertKey(mZero, "status", "exact")

	unreportedSummary := model.SummarizeUsage([]model.UsageRecord{
		model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(10_000, 0, 0), std),
	})
	mUnreported := decodeMap(unreportedSummary)
	assertKey(mUnreported, "main_cache_hit_rate", nil)
	assertKey(mUnreported, "known_cost_usd", 0.03)
	assertKey(mUnreported, "unknown_cost_count", float64(0))
	assertKey(mUnreported, "call_count", float64(1))
	assertKey(mUnreported, "main_cache_read_tokens", float64(0))
	assertKey(mUnreported, "main_cache_input_tokens", float64(0))

	zeroHitSummary := model.SummarizeUsage([]model.UsageRecord{
		model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(10_000, 0, 0, 0, 0), std),
	})
	assertKey(decodeMap(zeroHitSummary), "main_cache_hit_rate", float64(0))

	partialSummary := model.SummarizeUsage([]model.UsageRecord{
		model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), std),
		model.NewUsageRecord(model.UsagePurposeCompaction, nil, std),
	})
	mPartial := decodeMap(partialSummary)
	costMap, _ := mPartial["cost"].(map[string]any)
	assertKey(costMap, "cost_usd", nil)
	assertKey(costMap, "status", "unknown")
	assertKey(mPartial, "known_cost_usd", 0.1125)
	assertKey(mPartial, "unknown_cost_count", float64(1))

	var zeroSummary model.UsageSummary
	mZeroSummary := decodeMap(zeroSummary)
	zeroCostMap, _ := mZeroSummary["cost"].(map[string]any)
	assertKey(zeroCostMap, "cost_usd", float64(0))
	assertKey(zeroCostMap, "status", "exact")
	assertKey(mZeroSummary, "main_cache_hit_rate", nil)

	// Roundtrip across Cost, UsageRecord (including nil Usage), and UsageSummary states.
	testkit.AssertJSONRoundtrip(t, unknownCost)
	testkit.AssertJSONRoundtrip(t, zeroCost)
	testkit.AssertJSONRoundtrip(t, model.NewUsageSummary())
	testkit.AssertJSONRoundtrip(t, model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageWithCache(2_000, 80_000, 10_000, 1_000, 2_000), std))
	testkit.AssertJSONRoundtrip(t, model.NewUsageRecord(model.UsagePurposeCompaction, nil, std))
	testkit.AssertJSONRoundtrip(t, unreportedSummary)
	testkit.AssertJSONRoundtrip(t, zeroHitSummary)
	testkit.AssertJSONRoundtrip(t, partialSummary)
}
