package testkit

import "github.com/wax0629/eri/pkg/core/model"

// Pricing constructs a 4-rate *model.Pricing with ReasoningPer1M omitted (falling back to OutputPer1M).
func Pricing(source model.PricingSource, input, cacheRead, cacheWrite, output float64) *model.Pricing {
	return &model.Pricing{
		Source:             source,
		InputUncachedPer1M: Ptr(input),
		CacheReadPer1M:     Ptr(cacheRead),
		CacheWritePer1M:    Ptr(cacheWrite),
		OutputPer1M:        Ptr(output),
	}
}

// WithReasoningRate returns a cloned *model.Pricing with an explicit ReasoningPer1M rate.
func WithReasoningRate(p *model.Pricing, rate float64) *model.Pricing {
	cp := p.Clone()
	if cp == nil {
		cp = &model.Pricing{}
	}
	cp.ReasoningPer1M = Ptr(rate)
	return cp
}

// UsageWithCache constructs a normalized *model.Usage with HasCacheBreakdown set to true.
func UsageWithCache(uncachedInput, cacheRead, cacheWrite, output, reasoning int64) *model.Usage {
	return &model.Usage{
		UncachedInputTokens: uncachedInput,
		CacheReadTokens:     cacheRead,
		CacheWriteTokens:    cacheWrite,
		OutputTokens:        output,
		ReasoningTokens:     reasoning,
		HasCacheBreakdown:   true,
	}
}

// UsageNoCache constructs a *model.Usage without cache breakdown (cache buckets zeroed).
func UsageNoCache(input, output, reasoning int64) *model.Usage {
	return &model.Usage{
		UncachedInputTokens: input,
		OutputTokens:        output,
		ReasoningTokens:     reasoning,
		HasCacheBreakdown:   false,
	}
}

// UsageRecord constructs a model.UsageRecord for multi-call aggregation tests.
func UsageRecord(purpose model.UsagePurpose, usage *model.Usage, pricing *model.Pricing) model.UsageRecord {
	return model.UsageRecord{
		Purpose: purpose,
		Usage:   usage,
		Pricing: pricing,
	}
}
