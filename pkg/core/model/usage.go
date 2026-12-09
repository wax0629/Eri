package model

import "math"

const tokensPerMillion = 1_000_000.0

// RawUsage carries vendor-reported token counts prior to Eri's 5-bucket mutual-exclusion normalization.
//
// Input normalization:
//   - When HasCacheBreakdown is false, all reported input tokens are placed in UncachedInputTokens,
//     cache buckets are zeroed, and HasCacheBreakdown remains false.
//   - When HasCacheBreakdown is true and InputIncludesCache is true (e.g. OpenAI / Gemini total
//     prompt tokens), UncachedInputTokens = max(0, InputTokens - CacheReadTokens - CacheWriteTokens).
//   - When HasCacheBreakdown is true and InputIncludesCache is false (e.g. Anthropic input_tokens
//     already excluding cache), UncachedInputTokens = InputTokens directly.
//
// Output normalization:
//   - When OutputIncludesReasoning is true (e.g. OpenAI completion_tokens / output_tokens),
//     OutputTokens = max(0, OutputTokens - ReasoningTokens).
//   - When OutputIncludesReasoning is false (e.g. Gemini candidatesTokenCount), OutputTokens is kept
//     as reported alongside ReasoningTokens.
//
// Negative token counts from malformed upstream payloads are clamped to 0.
type RawUsage struct {
	InputTokens             int64
	CacheReadTokens         int64
	CacheWriteTokens        int64
	OutputTokens            int64
	ReasoningTokens         int64
	HasCacheBreakdown       bool
	InputIncludesCache      bool
	OutputIncludesReasoning bool
}

// NormalizeUsage converts vendor-reported token counts into Eri's 5 mutually exclusive Usage buckets.
func NormalizeUsage(raw RawUsage) *Usage {
	input := clampNonNegative(raw.InputTokens)
	output := clampNonNegative(raw.OutputTokens)
	reasoning := clampNonNegative(raw.ReasoningTokens)

	var (
		uncached   int64
		cacheRead  int64
		cacheWrite int64
	)
	if raw.HasCacheBreakdown {
		cacheRead = clampNonNegative(raw.CacheReadTokens)
		cacheWrite = clampNonNegative(raw.CacheWriteTokens)
		if raw.InputIncludesCache {
			uncached = subClampZero(subClampZero(input, cacheRead), cacheWrite)
		} else {
			uncached = input
		}
	} else {
		uncached = input
	}

	if raw.OutputIncludesReasoning {
		output = subClampZero(output, reasoning)
	}

	return &Usage{
		UncachedInputTokens: uncached,
		CacheReadTokens:     cacheRead,
		CacheWriteTokens:    cacheWrite,
		OutputTokens:        output,
		ReasoningTokens:     reasoning,
		HasCacheBreakdown:   raw.HasCacheBreakdown,
	}
}

// TotalInput returns the sum of the 3 mutually exclusive input buckets, or 0 if u is nil.
func (u *Usage) TotalInput() int64 {
	if u == nil {
		return 0
	}
	return u.UncachedInputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// TotalOutput returns the sum of the 2 mutually exclusive output buckets, or 0 if u is nil.
func (u *Usage) TotalOutput() int64 {
	if u == nil {
		return 0
	}
	return u.OutputTokens + u.ReasoningTokens
}

// TotalTokens returns TotalInput() + TotalOutput(), or 0 if u is nil.
func (u *Usage) TotalTokens() int64 {
	if u == nil {
		return 0
	}
	return u.TotalInput() + u.TotalOutput()
}

// CacheHitRate returns CacheReadTokens / TotalInput() when u is non-nil, HasCacheBreakdown is true,
// all buckets are non-negative, and TotalInput() > 0. Otherwise it returns nil ("unreported").
// An explicit zero-hit call with HasCacheBreakdown == true and TotalInput() > 0 returns a non-nil pointer to 0.0.
func (u *Usage) CacheHitRate() *float64 {
	if u == nil || !u.HasCacheBreakdown || !u.hasValidTokens() {
		return nil
	}
	totalInput := u.TotalInput()
	if totalInput <= 0 {
		return nil
	}
	rate := float64(u.CacheReadTokens) / float64(totalInput)
	return &rate
}

func (u *Usage) hasValidTokens() bool {
	return u.UncachedInputTokens >= 0 &&
		u.CacheReadTokens >= 0 &&
		u.CacheWriteTokens >= 0 &&
		u.OutputTokens >= 0 &&
		u.ReasoningTokens >= 0
}

// Cost represents the USD cost and tri-state confidence of a model call or aggregate summary.
// When Status is CostStatusUnknown, CostUSD is always nil (serialized as JSON null, never 0).
type Cost struct {
	CostUSD *float64   `json:"cost_usd"`
	Status  CostStatus `json:"status"`
}

// Clone returns a deep copy of c.
func (c Cost) Clone() Cost {
	cp := c
	cp.CostUSD = clonePtr(c.CostUSD)
	return cp
}

// CalculateCost computes the tri-state USD cost for a single model call using Eri's 5-bucket formula.
// Only non-zero usage buckets require a rate; omitted ReasoningPer1M falls back to OutputPer1M.
// Missing usage, invalid pricing, or any missing/invalid rate on a non-zero bucket yields
// Cost{CostUSD: nil, Status: CostStatusUnknown} (Issue #5 Invariant #6).
func CalculateCost(usage *Usage, pricing *Pricing) Cost {
	if usage == nil || !usage.hasValidTokens() || pricing == nil {
		return Cost{Status: CostStatusUnknown}
	}

	status, ok := costStatusForPricingSource(pricing.Source)
	if !ok {
		return Cost{Status: CostStatusUnknown}
	}

	reasoningRate := pricing.ReasoningPer1M
	if reasoningRate == nil {
		reasoningRate = pricing.OutputPer1M
	}

	buckets := [5]struct {
		tokens int64
		rate   *float64
	}{
		{usage.UncachedInputTokens, pricing.InputUncachedPer1M},
		{usage.CacheReadTokens, pricing.CacheReadPer1M},
		{usage.CacheWriteTokens, pricing.CacheWritePer1M},
		{usage.OutputTokens, pricing.OutputPer1M},
		{usage.ReasoningTokens, reasoningRate},
	}

	var weightedSum float64
	for _, b := range buckets {
		part, valid := bucketCost(b.tokens, b.rate)
		if !valid {
			return Cost{Status: CostStatusUnknown}
		}
		weightedSum += part
	}

	total := weightedSum / tokensPerMillion
	if math.IsNaN(total) || math.IsInf(total, 0) {
		return Cost{Status: CostStatusUnknown}
	}
	return Cost{
		CostUSD: &total,
		Status:  status,
	}
}

// UsageRecord represents a single model call's purpose, normalized usage, and pricing
// for multi-call cost and cache hit rate aggregation.
type UsageRecord struct {
	Purpose UsagePurpose `json:"purpose"`
	Usage   *Usage       `json:"usage,omitempty"`
	Pricing *Pricing     `json:"pricing,omitempty"`
}

// Clone returns a deep copy of r.
func (r UsageRecord) Clone() UsageRecord {
	cp := r
	cp.Usage = r.Usage.Clone()
	cp.Pricing = r.Pricing.Clone()
	return cp
}

// UsageSummary aggregates 5-bucket token totals, tri-state cost accounting, and main-loop
// cache hit rate across one or more model calls.
//
// When any call has unknown cost, Cost.CostUSD is nil and Cost.Status is CostStatusUnknown,
// while KnownCostUSD preserves the subtotal of known calls and UnknownCostCount records how
// many calls were missing cost. MainCacheHitRate aggregates only UsagePurposeMain calls with
// HasCacheBreakdown == true.
type UsageSummary struct {
	Usage            Usage    `json:"usage"`
	Cost             Cost     `json:"cost"`
	KnownCostUSD     float64  `json:"known_cost_usd"`
	UnknownCostCount int      `json:"unknown_cost_count"`
	MainCacheHitRate *float64 `json:"main_cache_hit_rate"`
	CallCount        int      `json:"call_count"`
}

// Clone returns a deep copy of s.
func (s UsageSummary) Clone() UsageSummary {
	cp := s
	cp.Cost = s.Cost.Clone()
	cp.MainCacheHitRate = clonePtr(s.MainCacheHitRate)
	return cp
}

// SummarizeUsage aggregates tokens, tri-state cost, and main-loop cache hit rate across records.
func SummarizeUsage(records []UsageRecord) UsageSummary {
	var (
		summary               UsageSummary
		knownCostUSD          float64
		unknownCostCount      int
		hasEstimated          bool
		mainCacheRead         int64
		mainInput             int64
		allHaveCacheBreakdown = len(records) > 0
	)

	summary.CallCount = len(records)

	for _, rec := range records {
		if rec.Usage != nil && rec.Usage.hasValidTokens() {
			summary.Usage.UncachedInputTokens += rec.Usage.UncachedInputTokens
			summary.Usage.CacheReadTokens += rec.Usage.CacheReadTokens
			summary.Usage.CacheWriteTokens += rec.Usage.CacheWriteTokens
			summary.Usage.OutputTokens += rec.Usage.OutputTokens
			summary.Usage.ReasoningTokens += rec.Usage.ReasoningTokens

			if !rec.Usage.HasCacheBreakdown {
				allHaveCacheBreakdown = false
			}
			if rec.Purpose == UsagePurposeMain && rec.Usage.HasCacheBreakdown {
				mainCacheRead += rec.Usage.CacheReadTokens
				mainInput += rec.Usage.TotalInput()
			}
		} else {
			allHaveCacheBreakdown = false
		}

		cost := CalculateCost(rec.Usage, rec.Pricing)
		switch cost.Status {
		case CostStatusExact:
			knownCostUSD += *cost.CostUSD
		case CostStatusEstimated:
			knownCostUSD += *cost.CostUSD
			hasEstimated = true
		default:
			unknownCostCount++
		}
	}

	summary.Usage.HasCacheBreakdown = allHaveCacheBreakdown
	summary.KnownCostUSD = knownCostUSD
	summary.UnknownCostCount = unknownCostCount

	switch {
	case unknownCostCount > 0:
		summary.Cost = Cost{Status: CostStatusUnknown}
	case hasEstimated:
		total := knownCostUSD
		summary.Cost = Cost{CostUSD: &total, Status: CostStatusEstimated}
	default:
		total := knownCostUSD
		summary.Cost = Cost{CostUSD: &total, Status: CostStatusExact}
	}

	if mainInput > 0 {
		rate := float64(mainCacheRead) / float64(mainInput)
		summary.MainCacheHitRate = &rate
	}

	return summary
}

func costStatusForPricingSource(source PricingSource) (CostStatus, bool) {
	switch source {
	case PricingSourceConfigured:
		return CostStatusExact, true
	case PricingSourceEstimated:
		return CostStatusEstimated, true
	default:
		return CostStatusUnknown, false
	}
}

func bucketCost(tokens int64, rate *float64) (float64, bool) {
	if tokens == 0 {
		return 0, true
	}
	if rate == nil || math.IsNaN(*rate) || math.IsInf(*rate, 0) || *rate < 0 {
		return 0, false
	}
	return float64(tokens) * *rate, true
}

func clampNonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func subClampZero(a, b int64) int64 {
	if a <= b {
		return 0
	}
	return a - b
}
