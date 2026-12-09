package model

import (
	"encoding/json"
	"math"
)

const tokensPerMillion = 1_000_000.0

// RawUsage carries vendor-reported token counts prior to Eri's 5-bucket mutual-exclusion normalization.
//
// Cache breakdown detection:
//   - When both CacheReadTokens and CacheWriteTokens are nil, the vendor did not report cache
//     breakdown: UncachedInputTokens = max(0, InputTokens), cache buckets are 0, and
//     HasCacheBreakdown is false.
//   - When either CacheReadTokens or CacheWriteTokens is non-nil (including a pointer to 0 for an
//     explicit 0% cache hit), HasCacheBreakdown is true and an omitted cache pointer defaults to 0.
//     If InputIncludesCache is true, UncachedInputTokens = max(0, InputTokens - cacheRead - cacheWrite);
//     otherwise UncachedInputTokens = max(0, InputTokens).
//
// Output normalization:
//   - When OutputIncludesReasoning is true, OutputTokens = max(0, OutputTokens - max(0, ReasoningTokens)).
//   - When OutputIncludesReasoning is false, OutputTokens is preserved alongside ReasoningTokens.
//
// Four-wire mapping summary:
//   - openai-completions / openai-responses: InputIncludesCache=true, OutputIncludesReasoning=true,
//     CacheReadTokens from prompt/input_tokens_details.cached_tokens (nil if omitted).
//   - anthropic-messages: InputIncludesCache=false, OutputIncludesReasoning=false,
//     CacheReadTokens/CacheWriteTokens from cache_read/cache_creation_input_tokens.
//   - google-gemini: InputIncludesCache=true, OutputIncludesReasoning=false,
//     CacheReadTokens from cachedContentTokenCount (nil if omitted).
//
// Negative raw token counts are clamped to 0 before any subtraction.
type RawUsage struct {
	InputTokens             int64
	CacheReadTokens         *int64
	CacheWriteTokens        *int64
	OutputTokens            int64
	ReasoningTokens         int64
	InputIncludesCache      bool
	OutputIncludesReasoning bool
}

// NormalizeUsage converts vendor-reported token counts into Eri's 5 mutually exclusive Usage buckets.
func NormalizeUsage(raw RawUsage) *Usage {
	input := clampNonNegative(raw.InputTokens)
	output := clampNonNegative(raw.OutputTokens)
	reasoning := clampNonNegative(raw.ReasoningTokens)
	hasCacheBreakdown := raw.CacheReadTokens != nil || raw.CacheWriteTokens != nil

	var (
		uncached   int64
		cacheRead  int64
		cacheWrite int64
	)
	if hasCacheBreakdown {
		if raw.CacheReadTokens != nil {
			cacheRead = clampNonNegative(*raw.CacheReadTokens)
		}
		if raw.CacheWriteTokens != nil {
			cacheWrite = clampNonNegative(*raw.CacheWriteTokens)
		}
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
		HasCacheBreakdown:   hasCacheBreakdown,
	}
}

// IsValid reports whether u is non-nil, has non-negative counts in all 5 buckets, and obeys the
// single-call cache breakdown invariant (when HasCacheBreakdown is false, cache buckets must be 0).
func (u *Usage) IsValid() bool {
	if u == nil {
		return false
	}
	if u.UncachedInputTokens < 0 ||
		u.CacheReadTokens < 0 ||
		u.CacheWriteTokens < 0 ||
		u.OutputTokens < 0 ||
		u.ReasoningTokens < 0 {
		return false
	}
	if !u.HasCacheBreakdown && (u.CacheReadTokens != 0 || u.CacheWriteTokens != 0) {
		return false
	}
	return true
}

// TotalInput returns the saturating sum of the 3 mutually exclusive input buckets,
// or 0 if u is nil or invalid.
func (u *Usage) TotalInput() int64 {
	if !u.IsValid() {
		return 0
	}
	return addSatNonNeg(addSatNonNeg(u.UncachedInputTokens, u.CacheReadTokens), u.CacheWriteTokens)
}

// TotalOutput returns the saturating sum of the 2 mutually exclusive output buckets,
// or 0 if u is nil or invalid.
func (u *Usage) TotalOutput() int64 {
	if !u.IsValid() {
		return 0
	}
	return addSatNonNeg(u.OutputTokens, u.ReasoningTokens)
}

// TotalTokens returns the saturating sum of all 5 buckets, or 0 if u is nil or invalid.
func (u *Usage) TotalTokens() int64 {
	if !u.IsValid() {
		return 0
	}
	return addSatNonNeg(u.TotalInput(), u.TotalOutput())
}

// CacheHitRate returns CacheReadTokens / TotalInput when u is valid, HasCacheBreakdown is true,
// and total input > 0. Otherwise it returns nil ("unreported").
// An explicit zero-hit call with HasCacheBreakdown == true and total input > 0 returns a non-nil pointer to 0.0.
func (u *Usage) CacheHitRate() *float64 {
	if !u.IsValid() || !u.HasCacheBreakdown {
		return nil
	}
	totalInput := float64(u.UncachedInputTokens) + float64(u.CacheReadTokens) + float64(u.CacheWriteTokens)
	if totalInput <= 0 {
		return nil
	}
	rate := float64(u.CacheReadTokens) / totalInput
	return &rate
}

// TokenTotals holds aggregated 5-bucket token counts across zero or more model calls.
// Unlike single-call Usage, it omits HasCacheBreakdown and CacheHitRate so callers always read
// main-loop hit rate from UsageSummary.MainCacheHitRate without accidentally mixing compaction calls.
type TokenTotals struct {
	UncachedInputTokens int64 `json:"uncached_input_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheWriteTokens    int64 `json:"cache_write_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	ReasoningTokens     int64 `json:"reasoning_tokens"`
}

// TotalInput returns the saturating sum of the 3 non-negative input buckets.
func (t TokenTotals) TotalInput() int64 {
	return addSatNonNeg(
		addSatNonNeg(clampNonNegative(t.UncachedInputTokens), clampNonNegative(t.CacheReadTokens)),
		clampNonNegative(t.CacheWriteTokens),
	)
}

// TotalOutput returns the saturating sum of the 2 non-negative output buckets.
func (t TokenTotals) TotalOutput() int64 {
	return addSatNonNeg(clampNonNegative(t.OutputTokens), clampNonNegative(t.ReasoningTokens))
}

// TotalTokens returns the saturating sum of all 5 non-negative buckets.
func (t TokenTotals) TotalTokens() int64 {
	return addSatNonNeg(t.TotalInput(), t.TotalOutput())
}

// Cost represents the USD cost and tri-state confidence of a model call or aggregate summary.
// When Status is CostStatusUnknown, CostUSD is always nil (serialized as JSON null, never 0).
// When Status is CostStatusExact or CostStatusEstimated, CostUSD is a non-nil finite value >= 0.
type Cost struct {
	CostUSD *float64   `json:"cost_usd"`
	Status  CostStatus `json:"status"`
}

// IsValid reports whether c satisfies Eri's tri-state cost invariant (Issue #5 §3.2 Invariant #6).
func (c Cost) IsValid() bool {
	switch c.Status {
	case CostStatusUnknown:
		return c.CostUSD == nil
	case CostStatusExact, CostStatusEstimated:
		return c.CostUSD != nil && isValidNonNegFloat(*c.CostUSD)
	default:
		return false
	}
}

// Clone returns a deep copy of c.
func (c Cost) Clone() Cost {
	cp := c
	cp.CostUSD = clonePtr(c.CostUSD)
	return cp
}

// CalculateCost computes the tri-state USD cost for a single model call using Eri's 5-bucket formula.
// Only non-zero usage buckets require a rate (nil rates on zero-usage buckets are permitted, while
// corrupted negative/NaN/Inf rates are always rejected). Omitted ReasoningPer1M falls back to OutputPer1M.
// Missing/invalid usage, missing/invalid pricing, or a missing rate on any non-zero bucket yields
// Cost{CostUSD: nil, Status: CostStatusUnknown} (Issue #5 §3.2 Invariant #6).
func CalculateCost(usage *Usage, pricing *Pricing) Cost {
	if !usage.IsValid() || pricing == nil {
		return Cost{Status: CostStatusUnknown}
	}

	status, ok := costStatusForPricingSource(pricing.Source)
	if !ok || !hasValidPricingRates(pricing) {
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
	if !isValidNonNegFloat(total) {
		return Cost{Status: CostStatusUnknown}
	}
	return Cost{
		CostUSD: &total,
		Status:  status,
	}
}

// UsageRecord represents a single model call's purpose, normalized usage, and frozen call-time cost.
// Storing frozen Cost allows historical SQLite spans to be aggregated without re-pricing against
// mutable models.json rates. Only records with Purpose == UsagePurposeMain enter MainCacheHitRate;
// all other purposes (including UsagePurposeCompaction or unset "") still contribute to Tokens and Cost.
type UsageRecord struct {
	Purpose UsagePurpose `json:"purpose"`
	Usage   *Usage       `json:"usage,omitempty"`
	Cost    Cost         `json:"cost"`
}

// NewUsageRecord constructs a UsageRecord by computing and freezing Cost from usage and pricing.
func NewUsageRecord(purpose UsagePurpose, usage *Usage, pricing *Pricing) UsageRecord {
	return UsageRecord{
		Purpose: purpose,
		Usage:   usage.Clone(),
		Cost:    CalculateCost(usage, pricing),
	}
}

// Clone returns a deep copy of r.
func (r UsageRecord) Clone() UsageRecord {
	cp := r
	cp.Usage = r.Usage.Clone()
	cp.Cost = r.Cost.Clone()
	return cp
}

// UsageSummary aggregates 5-bucket token totals, tri-state cost accounting, and main-loop
// cache hit rate across zero or more model calls.
//
// UsageSummary is an incrementally updatable, JSON-persistable monoid: MainCacheReadTokens and
// MainCacheInputTokens preserve the exact main-loop numerator/denominator so crash-recovered runs
// and multi-run rollups can merge without loss.
//
// When any call has unknown cost, Cost.CostUSD is nil and Cost.Status is CostStatusUnknown,
// while KnownCostUSD preserves the finite subtotal of known calls and UnknownCostCount records
// how many calls lacked a valid cost. An empty summary (0 calls) has Cost $0.00 (exact) and
// MainCacheHitRate == nil.
type UsageSummary struct {
	Tokens               TokenTotals `json:"tokens"`
	Cost                 Cost        `json:"cost"`
	KnownCostUSD         float64     `json:"known_cost_usd"`
	UnknownCostCount     int         `json:"unknown_cost_count"`
	MainCacheReadTokens  int64       `json:"main_cache_read_tokens"`
	MainCacheInputTokens int64       `json:"main_cache_input_tokens"`
	MainCacheHitRate     *float64    `json:"main_cache_hit_rate"`
	CallCount            int         `json:"call_count"`
}

// NewUsageSummary returns the empty identity UsageSummary (0 calls, $0.00 exact, nil MainCacheHitRate).
func NewUsageSummary() UsageSummary {
	zero := 0.0
	return UsageSummary{
		Cost: Cost{CostUSD: &zero, Status: CostStatusExact},
	}
}

// Clone returns a deep copy of s.
func (s UsageSummary) Clone() UsageSummary {
	cp := s
	cp.Cost = s.Cost.Clone()
	cp.MainCacheHitRate = clonePtr(s.MainCacheHitRate)
	return cp
}

// MarshalJSON canonicalizes a zero-value UsageSummary to NewUsageSummary()
// so persisting an uninitialized summary never emits invalid status "".
func (s UsageSummary) MarshalJSON() ([]byte, error) {
	type usageSummaryJSON UsageSummary
	if s == (UsageSummary{}) {
		return json.Marshal(usageSummaryJSON(NewUsageSummary()))
	}
	return json.Marshal(usageSummaryJSON(s))
}

// Add folds a single UsageRecord into s in place. Safe on a zero-value UsageSummary; no-op if s is nil.
func (s *UsageSummary) Add(rec UsageRecord) {
	if s == nil {
		return
	}
	if s.CallCount == 0 {
		*s = NewUsageSummary()
	}

	s.CallCount++

	validUsage := rec.Usage.IsValid()
	if validUsage {
		s.Tokens.UncachedInputTokens = addSatNonNeg(s.Tokens.UncachedInputTokens, rec.Usage.UncachedInputTokens)
		s.Tokens.CacheReadTokens = addSatNonNeg(s.Tokens.CacheReadTokens, rec.Usage.CacheReadTokens)
		s.Tokens.CacheWriteTokens = addSatNonNeg(s.Tokens.CacheWriteTokens, rec.Usage.CacheWriteTokens)
		s.Tokens.OutputTokens = addSatNonNeg(s.Tokens.OutputTokens, rec.Usage.OutputTokens)
		s.Tokens.ReasoningTokens = addSatNonNeg(s.Tokens.ReasoningTokens, rec.Usage.ReasoningTokens)

		if rec.Purpose == UsagePurposeMain && rec.Usage.HasCacheBreakdown {
			s.MainCacheReadTokens = addSatNonNeg(s.MainCacheReadTokens, rec.Usage.CacheReadTokens)
			s.MainCacheInputTokens = addSatNonNeg(s.MainCacheInputTokens, rec.Usage.TotalInput())
		}
	}

	hasEstimated := s.Cost.Status == CostStatusEstimated
	if validUsage && rec.Cost.IsValid() && rec.Cost.Status != CostStatusUnknown {
		nextKnown := s.KnownCostUSD + *rec.Cost.CostUSD
		if isValidNonNegFloat(nextKnown) {
			s.KnownCostUSD = nextKnown
			if rec.Cost.Status == CostStatusEstimated {
				hasEstimated = true
			}
		} else {
			s.UnknownCostCount++
		}
	} else {
		s.UnknownCostCount++
	}

	s.recomputeDerived(hasEstimated)
}

// Merge returns the lossless combination of s and other without mutating either input.
func (s UsageSummary) Merge(other UsageSummary) UsageSummary {
	if s.CallCount <= 0 && other.CallCount <= 0 {
		return NewUsageSummary()
	}
	if s.CallCount <= 0 {
		return other.sanitizedClone()
	}
	if other.CallCount <= 0 {
		return s.sanitizedClone()
	}

	left := s.sanitizedClone()
	right := other.sanitizedClone()

	merged := UsageSummary{
		Tokens: TokenTotals{
			UncachedInputTokens: addSatNonNeg(left.Tokens.UncachedInputTokens, right.Tokens.UncachedInputTokens),
			CacheReadTokens:     addSatNonNeg(left.Tokens.CacheReadTokens, right.Tokens.CacheReadTokens),
			CacheWriteTokens:    addSatNonNeg(left.Tokens.CacheWriteTokens, right.Tokens.CacheWriteTokens),
			OutputTokens:        addSatNonNeg(left.Tokens.OutputTokens, right.Tokens.OutputTokens),
			ReasoningTokens:     addSatNonNeg(left.Tokens.ReasoningTokens, right.Tokens.ReasoningTokens),
		},
		UnknownCostCount:     left.UnknownCostCount + right.UnknownCostCount,
		MainCacheReadTokens:  addSatNonNeg(left.MainCacheReadTokens, right.MainCacheReadTokens),
		MainCacheInputTokens: addSatNonNeg(left.MainCacheInputTokens, right.MainCacheInputTokens),
		CallCount:            left.CallCount + right.CallCount,
	}

	hasEstimated := left.Cost.Status == CostStatusEstimated || right.Cost.Status == CostStatusEstimated
	nextKnown := left.KnownCostUSD + right.KnownCostUSD
	if isValidNonNegFloat(nextKnown) {
		merged.KnownCostUSD = nextKnown
	} else {
		merged.KnownCostUSD = left.KnownCostUSD
		merged.UnknownCostCount++
	}

	merged.recomputeDerived(hasEstimated)
	return merged
}

// SummarizeUsage aggregates tokens, tri-state cost, and main-loop cache hit rate across records.
func SummarizeUsage(records []UsageRecord) UsageSummary {
	summary := NewUsageSummary()
	for _, rec := range records {
		summary.Add(rec)
	}
	return summary
}

func (s *UsageSummary) recomputeDerived(hasEstimated bool) {
	if !isValidNonNegFloat(s.KnownCostUSD) {
		s.KnownCostUSD = 0
		if s.UnknownCostCount == 0 {
			s.UnknownCostCount = 1
		}
	}
	switch {
	case s.UnknownCostCount > 0:
		s.Cost = Cost{Status: CostStatusUnknown}
	case hasEstimated:
		total := s.KnownCostUSD
		s.Cost = Cost{CostUSD: &total, Status: CostStatusEstimated}
	default:
		total := s.KnownCostUSD
		s.Cost = Cost{CostUSD: &total, Status: CostStatusExact}
	}

	s.MainCacheReadTokens = clampNonNegative(s.MainCacheReadTokens)
	s.MainCacheInputTokens = clampNonNegative(s.MainCacheInputTokens)
	if s.MainCacheReadTokens > s.MainCacheInputTokens {
		s.MainCacheReadTokens = s.MainCacheInputTokens
	}
	if s.MainCacheInputTokens > 0 {
		rate := float64(s.MainCacheReadTokens) / float64(s.MainCacheInputTokens)
		s.MainCacheHitRate = &rate
	} else {
		s.MainCacheHitRate = nil
	}
}

func (s UsageSummary) sanitizedClone() UsageSummary {
	cp := s.Clone()
	cp.Tokens = TokenTotals{
		UncachedInputTokens: clampNonNegative(cp.Tokens.UncachedInputTokens),
		CacheReadTokens:     clampNonNegative(cp.Tokens.CacheReadTokens),
		CacheWriteTokens:    clampNonNegative(cp.Tokens.CacheWriteTokens),
		OutputTokens:        clampNonNegative(cp.Tokens.OutputTokens),
		ReasoningTokens:     clampNonNegative(cp.Tokens.ReasoningTokens),
	}
	if cp.UnknownCostCount < 0 {
		cp.UnknownCostCount = 0
	}
	hasEstimated := cp.Cost.Status == CostStatusEstimated
	if (!cp.Cost.IsValid() || cp.Cost.Status == CostStatusUnknown) && cp.UnknownCostCount == 0 {
		cp.UnknownCostCount = 1
	}
	cp.recomputeDerived(hasEstimated)
	return cp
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

func hasValidPricingRates(p *Pricing) bool {
	for _, r := range [5]*float64{
		p.InputUncachedPer1M,
		p.CacheReadPer1M,
		p.CacheWritePer1M,
		p.OutputPer1M,
		p.ReasoningPer1M,
	} {
		if r != nil && !isValidNonNegFloat(*r) {
			return false
		}
	}
	return true
}

func bucketCost(tokens int64, rate *float64) (float64, bool) {
	if tokens == 0 {
		return 0, true
	}
	if rate == nil {
		return 0, false
	}
	return float64(tokens) * *rate, true
}

func isValidNonNegFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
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

func addSatNonNeg(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
