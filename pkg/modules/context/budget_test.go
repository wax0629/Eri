package context_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
)

func TestComputeThresholds(t *testing.T) {
	cases := []struct {
		name                                                                               string
		spec                                                                               model.ModelSpec
		cfg                                                                                ctxmod.Config
		wantWEff, wantROut, wantBSafe, wantT2, wantT1, wantReclaim, wantT1Tail, wantT2Tail int64
		wantHard, wantSumBudget                                                            int64
	}{
		{"unknown_window_defaults_272k", model.ModelSpec{Provider: "anthropic", Model: "claude-x"}, ctxmod.Config{}, 272000, 8192, 20000, 243808, 243808, 0, 40000, 20000, 263808, 4096},
		{"window_200k_reference", model.ModelSpec{Provider: "anthropic", Model: "claude-200k", ContextWindow: 200000, MaxOutput: 8192}, ctxmod.Config{}, 200000, 8192, 20000, 171808, 171808, 0, 40000, 20000, 191808, 4096},
		{"window_128k_adaptive_bsafe", model.ModelSpec{Provider: "openai", Model: "gpt-128k", ContextWindow: 128000, MaxOutput: 8192}, ctxmod.Config{}, 128000, 8192, 16000, 103808, 103808, 0, 25952, 20000, 119808, 4096},
		{"window_100k_maxout_4096", model.ModelSpec{Provider: "openai", Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}, ctxmod.Config{}, 100000, 4096, 12500, 83404, 83404, 0, 20851, 16680, 95904, 4096},
		{"window_32k_small_adaptive", model.ModelSpec{Provider: "local", Model: "llama-32k", ContextWindow: 32000, MaxOutput: 8192}, ctxmod.Config{}, 32000, 8000, 4000, 20000, 20000, 0, 5000, 4000, 24000, 2000},
		{"large_1m_clamped_272k", model.ModelSpec{Provider: "google", Model: "gemini-pro", ContextWindow: 1000000, MaxOutput: 16384}, ctxmod.Config{}, 272000, 16384, 20000, 235616, 235616, 0, 40000, 20000, 983616, 4096},
		{"global_disable_soft_cap", model.ModelSpec{Provider: "google", Model: "gemini-pro", ContextWindow: 1000000, MaxOutput: 16384}, ctxmod.Config{DisableSoftCap: true}, 1000000, 16384, 20000, 963616, 963616, 0, 40000, 20000, 983616, 4096},
		{"per_model_provider_qualified_override", model.ModelSpec{Provider: "google", Model: "gemini-pro", ContextWindow: 1000000, MaxOutput: 8192}, ctxmod.Config{ModelWindowOverrides: map[string]ctxmod.WindowOverride{"gemini-pro": {DisableSoftCap: true}, "google/gemini-pro": {EffectiveWindow: 400000}}}, 400000, 8192, 20000, 371808, 371808, 0, 40000, 20000, 991808, 4096},
		{"per_model_override_clamped_raw", model.ModelSpec{Provider: "openai", Model: "small", ContextWindow: 128000, MaxOutput: 4096}, ctxmod.Config{ModelWindowOverrides: map[string]ctxmod.WindowOverride{"small": {EffectiveWindow: 500000}}}, 128000, 4096, 16000, 107904, 107904, 0, 26976, 20000, 123904, 4096},
		{"per_model_bare_disable_cap", model.ModelSpec{Provider: "anthropic", Model: "claude-1m", ContextWindow: 500000, MaxOutput: 8192}, ctxmod.Config{ModelWindowOverrides: map[string]ctxmod.WindowOverride{"claude-1m": {DisableSoftCap: true}}}, 500000, 8192, 20000, 471808, 471808, 0, 40000, 20000, 491808, 4096},
		{"huge_max_output_bounded_by_quarter_and_32k", model.ModelSpec{Provider: "openai", Model: "o-huge", ContextWindow: 64000, MaxOutput: 128000}, ctxmod.Config{}, 64000, 16000, 8000, 40000, 40000, 0, 10000, 8000, 48000, 4000},
		{"early_ratio_080_272k_reclaim_capped_10k", model.ModelSpec{Provider: "anthropic", Model: "claude-x"}, ctxmod.Config{Tier1TriggerRatio: 0.80}, 272000, 8192, 20000, 243808, 195046, 10000, 40000, 20000, 263808, 4096},
		{"early_ratio_080_100k_reclaim_proportional", model.ModelSpec{Provider: "openai", Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}, ctxmod.Config{Tier1TriggerRatio: 0.80}, 100000, 4096, 12500, 83404, 66723, 5337, 20851, 16680, 95904, 4096},
		{"early_ratio_080_16k_reclaim_floored_1k", model.ModelSpec{Provider: "local", Model: "small-16k", ContextWindow: 16000, MaxOutput: 4096}, ctxmod.Config{Tier1TriggerRatio: 0.80}, 16000, 4000, 2000, 10000, 8000, 1000, 2500, 2000, 12000, 1000},
		{"explicit_safety_buffer_clamped_tiny_window", model.ModelSpec{Provider: "local", Model: "tiny", ContextWindow: 8000, MaxOutput: 4096}, ctxmod.Config{SafetyBuffer: 10000}, 8000, 2000, 3000, 3000, 3000, 0, 750, 600, 6000, 300},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ctxmod.ComputeThresholds(tc.spec, tc.cfg)
			if got.EffectiveWindow != tc.wantWEff || got.OutputReserve != tc.wantROut ||
				got.SafetyBuffer != tc.wantBSafe || got.T2Compact != tc.wantT2 ||
				got.T1Mask != tc.wantT1 || got.MinReclaimTokens != tc.wantReclaim ||
				got.Tier1ProtectedTailTokens != tc.wantT1Tail || got.Tier2ProtectedTailTokens != tc.wantT2Tail ||
				got.HardInputLimit != tc.wantHard || got.SummarySoftBudgetTokens != tc.wantSumBudget {
				t.Fatalf("ComputeThresholds() = %+v, want WEff=%d ROut=%d BSafe=%d T2=%d T1=%d Reclaim=%d T1Tail=%d T2Tail=%d Hard=%d SumBudget=%d",
					got, tc.wantWEff, tc.wantROut, tc.wantBSafe, tc.wantT2, tc.wantT1, tc.wantReclaim, tc.wantT1Tail, tc.wantT2Tail, tc.wantHard, tc.wantSumBudget)
			}
			if got.T1Mask > got.T2Compact || got.T1Mask <= 0 || got.Tier2ProtectedTailTokens > got.Tier1ProtectedTailTokens {
				t.Fatalf("invalid threshold ordering: %+v", got)
			}
		})
	}
}

func TestConfigValidationRejectsBadValues(t *testing.T) {
	st, _ := openTestStore(t)
	badCfgs := []ctxmod.Config{
		{Store: st, Tier1TriggerRatio: -0.1}, {Store: st, Tier1TriggerRatio: 1.1},
		{Store: st, Tier1TriggerRatio: math.NaN()}, {Store: st, Tier1TriggerRatio: math.Inf(1)},
		{Store: st, MinReclaimTokens: -1}, {Store: st, Tier1ProtectedTailTokens: -1},
		{Store: st, Tier2ProtectedTailTokens: -1}, {Store: st, MaskMinBytes: -1},
		{Store: st, SummarySoftBudgetTokens: -1}, {Store: st, MaxCompactionChunkTokens: -1},
	}
	for i, cfg := range badCfgs {
		if _, err := ctxmod.NewEngine(cfg); err == nil {
			t.Fatalf("case %d: expected validation error for %+v", i, cfg)
		}
	}
}

func TestFindProtectedTailBoundary(t *testing.T) {
	txt := func(seq int64, role model.Role, n int) store.StoredMessage {
		return store.StoredMessage{Seq: seq, Role: role, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: strings.Repeat("x", n)}}}
	}
	tuse := func(seq int64, ids ...string) store.StoredMessage {
		blks := make([]model.ContentBlock, len(ids))
		for i, id := range ids {
			blks[i] = model.ContentBlock{Type: model.BlockTypeToolUse, ToolUseID: id, ToolName: "bash", ToolInput: json.RawMessage(`{}`)}
		}
		return store.StoredMessage{Seq: seq, Role: model.RoleAssistant, Content: blks}
	}
	tres := func(seq int64, id string, n int) store.StoredMessage {
		return store.StoredMessage{Seq: seq, Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: id, ToolName: "bash", ToolOutput: strings.Repeat("y", n)}}}
	}
	aborted := func(seq int64, n int) store.StoredMessage {
		return store.StoredMessage{Seq: seq, Role: model.RoleAssistant, StopReason: model.StopReasonAborted, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: strings.Repeat("a", n)}}}
	}

	cases := []struct {
		name    string
		msgs    []store.StoredMessage
		budget  int64
		wantSeq int64
		wantOK  bool
	}{
		{"reverse_layer3_budget_excludes_older_tool_result", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1"), tres(3, "c1", 8000), txt(4, model.RoleAssistant, 4000), txt(5, model.RoleUser, 40)}, 1500, 3, true},
		{"hard_floor_protects_oversized_unconsumed_latest_tool_step", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1"), tres(3, "c1", 20000), tuse(4, "c2"), tres(5, "c2", 80000)}, 5000, 3, true},
		{"steer_after_unconsumed_tool_result_protects_tool_step", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1"), tres(3, "c1", 24000), txt(4, model.RoleUser, 40), txt(5, model.RoleUser, 40)}, 5000, 1, true},
		{"aborted_assistant_and_steer_still_protect_unconsumed_tool_step", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1"), tres(3, "c1", 24000), aborted(4, 20), txt(5, model.RoleUser, 40)}, 5000, 1, true},
		{"steer_then_aborted_then_retry_protects_unconsumed_tool_step", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1"), tres(3, "c1", 26000), txt(4, model.RoleUser, 40), aborted(5, 20), txt(6, model.RoleUser, 40)}, 5000, 1, true},
		{"trailing_aborted_assistant_protects_unconsumed_tool_step", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1"), tres(3, "c1", 26000), aborted(4, 20)}, 5000, 1, true},
		{"dropped_aborted_assistant_tokens_do_not_consume_tail_budget", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1"), tres(3, "c1", 4000), aborted(4, 40000), txt(5, model.RoleAssistant, 400), txt(6, model.RoleUser, 40)}, 2000, 0, false},
		{"hard_floor_protects_latest_user_assistant_turn", []store.StoredMessage{txt(1, model.RoleUser, 40), txt(2, model.RoleAssistant, 40), txt(3, model.RoleUser, 40000), txt(4, model.RoleAssistant, 400)}, 1000, 2, true},
		{"never_splits_multi_tool_use_result_pair", []store.StoredMessage{txt(1, model.RoleUser, 40), tuse(2, "c1", "c2"), tres(3, "c1", 12000), tres(4, "c2", 4000), txt(5, model.RoleAssistant, 400), txt(6, model.RoleUser, 40)}, 2000, 1, true},
		{"all_messages_fit_within_tail_budget", []store.StoredMessage{txt(1, model.RoleUser, 100), txt(2, model.RoleAssistant, 100)}, 40000, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seq, ok := ctxmod.FindProtectedTailBoundary(tc.msgs, tc.msgs, nil, tc.budget)
			if seq != tc.wantSeq || ok != tc.wantOK {
				t.Fatalf("FindProtectedTailBoundary = (%d, %v), want (%d, %v)", seq, ok, tc.wantSeq, tc.wantOK)
			}
		})
	}
}

func TestEstimateInputTokens(t *testing.T) {
	baseTime := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	spec := model.ModelSpec{Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet"}

	t.Run("same_model_anchor_sums_all_input_buckets_plus_delta", func(t *testing.T) {
		stored := []store.StoredMessage{
			{Seq: 1, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hello"}}, CreatedAt: baseTime},
			{
				Seq: 2, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
				Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: strings.Repeat("a", 400)}},
				Usage:   &model.Usage{UncachedInputTokens: 1000, CacheReadTokens: 50000, CacheWriteTokens: 10000, HasCacheBreakdown: true}, CreatedAt: baseTime.Add(time.Second),
			},
			{Seq: 3, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: strings.Repeat("b", 800)}}, CreatedAt: baseTime.Add(2 * time.Second)},
		}
		est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{ModelSpec: spec, StoredMessages: stored, Layer4Prompts: []string{"now=2026-12-21"}})
		if est.Source != ctxmod.EstimateSourceAnchored || est.AnchorSeq != 2 || est.AnchorBase != 61000 || est.Delta <= 300 || est.Tokens != est.AnchorBase+est.Delta {
			t.Fatalf("unexpected anchored estimate: %+v", est)
		}
	})

	t.Run("skips_aborted_nil_usage_and_anchors_earlier", func(t *testing.T) {
		stored := []store.StoredMessage{
			{Seq: 2, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ok"}}, Usage: &model.Usage{UncachedInputTokens: 20000}, CreatedAt: baseTime},
			{Seq: 4, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, StopReason: model.StopReasonAborted, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "partial"}}, CreatedAt: baseTime.Add(time.Second)},
		}
		if est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{ModelSpec: spec, StoredMessages: stored}); est.Source != ctxmod.EstimateSourceAnchored || est.AnchorSeq != 2 || est.AnchorBase != 20000 {
			t.Fatalf("expected anchor seq=2 base=20000, got %+v", est)
		}
	})

	t.Run("different_model_falls_back_to_cold_start_layers_1_to_4", func(t *testing.T) {
		stored := []store.StoredMessage{
			{Seq: 1, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "检查中文和ASCII"}, {Type: model.BlockTypeMedia, Media: &model.Media{MIME: "image/png", Data: make([]byte, 100)}}}},
			{Seq: 2, Role: model.RoleAssistant, Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-5", Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "answer"}}, Usage: &model.Usage{UncachedInputTokens: 90000}},
		}
		est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{
			ModelSpec: spec, Layer1System: strings.Repeat("sys ", 100),
			Tools:          []model.ToolDefinition{{Name: "read", Description: "read file", Parameters: json.RawMessage(`{"type":"object"}`)}},
			Layer2Summary:  "## Goal\nKeep invariant",
			StoredMessages: stored, Layer4Prompts: []string{"branch=main"},
		})
		if est.Source != ctxmod.EstimateSourceColdStart || est.Tokens < 1100 || est.Tokens > 5000 {
			t.Fatalf("unexpected cold start estimate: %+v", est)
		}
	})

	t.Run("newer_compaction_invalidates_stale_anchor", func(t *testing.T) {
		stored := []store.StoredMessage{{
			Seq: 8, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "done"}}, Usage: &model.Usage{UncachedInputTokens: 64000}, CreatedAt: baseTime,
		}}
		if est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{
			ModelSpec: spec, Layer2Summary: "compact summary", StoredMessages: stored, CompactedUpTo: 6, CompactedAt: baseTime.Add(time.Minute),
		}); est.Source != ctxmod.EstimateSourceColdStart {
			t.Fatalf("expected cold_start after newer compaction, got %+v", est)
		}
	})

	t.Run("post_anchor_masking_subtracts_only_incremental_range", func(t *testing.T) {
		stored := []store.StoredMessage{
			{Seq: 1, Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "c1", ToolOutput: strings.Repeat("x", 4000)}}},
			{Seq: 2, Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "c2", ToolOutput: strings.Repeat("y", 4000)}}},
			{Seq: 3, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ok"}}, Usage: &model.Usage{UncachedInputTokens: 65000}},
		}
		projected := []model.Message{
			{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "c1", ToolOutput: "[masked]"}}},
			{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "c2", ToolOutput: "[masked]"}}},
			stored[2].ToModelMessage(),
		}
		// Anchor already reflected seq 1 masked; only seq 2 (~998 tokens) may be subtracted.
		est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{
			ModelSpec: spec, StoredMessages: stored, Messages: projected,
			MaskedUpTo: 2, AnchorMaskedUpTo: 1, AnchorMaskedKnown: true,
		})
		if est.Source != ctxmod.EstimateSourceAnchored || est.Tokens < 63900 || est.Tokens > 64200 {
			t.Fatalf("expected ~1000 tokens subtracted (not 2000), got %+v", est)
		}
		// Without a known anchor baseline, stay conservative (subtract 0).
		cons := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{
			ModelSpec: spec, StoredMessages: stored, Messages: projected, MaskedUpTo: 2,
		})
		if cons.Source != ctxmod.EstimateSourceAnchored || cons.Tokens < 65000 {
			t.Fatalf("unknown anchor baseline must not subtract savings, got %+v", cons)
		}
	})

	t.Run("saturated_max_int64_usage_does_not_overflow_to_zero", func(t *testing.T) {
		stored := []store.StoredMessage{{
			Seq: 2, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ok"}},
			Usage:   &model.Usage{UncachedInputTokens: math.MaxInt64},
		}}
		if est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{ModelSpec: spec, StoredMessages: stored, Layer1Delta: 100}); est.Tokens != math.MaxInt64 {
			t.Fatalf("saturated usage overflowed: got %+v, want MaxInt64", est)
		}
	})

	t.Run("mismatched_messages_falls_back_to_cold_start_over_caller_view", func(t *testing.T) {
		stored := []store.StoredMessage{
			{Seq: 1, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: strings.Repeat("filtered", 1000)}}},
			{Seq: 2, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ok"}}, Usage: &model.Usage{UncachedInputTokens: 50000}},
		}
		filtered := []model.Message{stored[1].ToModelMessage()}
		if est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{ModelSpec: spec, StoredMessages: stored, Messages: filtered}); est.Source != ctxmod.EstimateSourceColdStart || est.Tokens > 100 {
			t.Fatalf("mismatched Messages should cold-start over filtered view, got %+v", est)
		}
	})
}
