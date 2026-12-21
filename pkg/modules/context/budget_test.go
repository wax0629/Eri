package context_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
)

func TestComputeThresholds(t *testing.T) {
	cases := []struct {
		name                                                   string
		spec                                                   model.ModelSpec
		cfg                                                    ctxmod.Config
		wantWEff, wantROut, wantT2, wantT1, wantHyst, wantHard int64
	}{
		{"acceptance_100k_exact", model.ModelSpec{Provider: "openai", Model: "gpt-test", ContextWindow: 100000, MaxOutput: 4096}, ctxmod.Config{}, 100000, 4096, 75000, 60000, 51000, 95904},
		{"unknown_window_defaults_272k", model.ModelSpec{Provider: "anthropic", Model: "claude-x"}, ctxmod.Config{}, 272000, 8192, 204000, 163200, 138720, 263808},
		{"large_1m_clamped_272k", model.ModelSpec{Provider: "google", Model: "gemini-pro", ContextWindow: 1000000, MaxOutput: 16384}, ctxmod.Config{}, 272000, 16384, 204000, 163200, 138720, 983616},
		{"global_disable_soft_cap", model.ModelSpec{Provider: "google", Model: "gemini-pro", ContextWindow: 1000000, MaxOutput: 16384}, ctxmod.Config{DisableSoftCap: true}, 1000000, 16384, 750000, 600000, 510000, 983616},
		{
			"per_model_provider_qualified_override",
			model.ModelSpec{Provider: "google", Model: "gemini-pro", ContextWindow: 1000000, MaxOutput: 8192},
			ctxmod.Config{ModelWindowOverrides: map[string]ctxmod.WindowOverride{"gemini-pro": {DisableSoftCap: true}, "google/gemini-pro": {EffectiveWindow: 400000}}},
			400000, 8192, 300000, 240000, 204000, 991808,
		},
		{
			"per_model_override_clamped_raw",
			model.ModelSpec{Provider: "openai", Model: "small", ContextWindow: 128000, MaxOutput: 4096},
			ctxmod.Config{ModelWindowOverrides: map[string]ctxmod.WindowOverride{"small": {EffectiveWindow: 500000}}},
			128000, 4096, 96000, 76800, 65280, 123904,
		},
		{
			"per_model_bare_disable_cap",
			model.ModelSpec{Provider: "anthropic", Model: "claude-1m", ContextWindow: 500000, MaxOutput: 8192},
			ctxmod.Config{ModelWindowOverrides: map[string]ctxmod.WindowOverride{"claude-1m": {DisableSoftCap: true}}},
			500000, 8192, 375000, 300000, 255000, 491808,
		},
		{"small_window_headroom_wins", model.ModelSpec{Provider: "local", Model: "llama", ContextWindow: 40000, MaxOutput: 8192}, ctxmod.Config{}, 40000, 8192, 15424, 12339, 10488, 31808},
		{"huge_max_output_bounded", model.ModelSpec{Provider: "openai", Model: "o-huge", ContextWindow: 64000, MaxOutput: 128000}, ctxmod.Config{}, 64000, 16000, 31616, 25292, 21498, 48000},
		{"tiny_window_stays_positive", model.ModelSpec{Provider: "local", Model: "tiny", ContextWindow: 8000, MaxOutput: 4096}, ctxmod.Config{}, 8000, 2000, 3000, 2400, 2040, 6000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ctxmod.ComputeThresholds(tc.spec, tc.cfg)
			if got.EffectiveWindow != tc.wantWEff || got.OutputReserve != tc.wantROut ||
				got.T2Compact != tc.wantT2 || got.T1Mask != tc.wantT1 ||
				got.T1HysteresisTarget != tc.wantHyst || got.HardInputLimit != tc.wantHard {
				t.Fatalf("ComputeThresholds() = %+v, want WEff=%d ROut=%d T2=%d T1=%d Hyst=%d Hard=%d",
					got, tc.wantWEff, tc.wantROut, tc.wantT2, tc.wantT1, tc.wantHyst, tc.wantHard)
			}
			if got.T1Mask > got.T2Compact || got.T1HysteresisTarget > got.T1Mask || got.T1Mask <= 0 {
				t.Fatalf("invalid threshold ordering: %+v", got)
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
				Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: strings.Repeat("a", 400)}},
				Usage:     &model.Usage{UncachedInputTokens: 1000, CacheReadTokens: 50000, CacheWriteTokens: 10000, HasCacheBreakdown: true},
				CreatedAt: baseTime.Add(time.Second),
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
		est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{ModelSpec: spec, StoredMessages: stored})
		if est.Source != ctxmod.EstimateSourceAnchored || est.AnchorSeq != 2 || est.AnchorBase != 20000 {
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

	t.Run("post_anchor_masking_subtracts_pre_anchor_savings", func(t *testing.T) {
		stored := []store.StoredMessage{
			{Seq: 1, Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "c1", ToolOutput: strings.Repeat("x", 4000)}}, CreatedAt: baseTime},
			{Seq: 2, Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ok"}}, Usage: &model.Usage{UncachedInputTokens: 65000}, CreatedAt: baseTime.Add(time.Second)},
		}
		projected := []model.Message{
			{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "c1", ToolOutput: "[masked]"}}},
			stored[1].ToModelMessage(),
		}
		if est := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{
			ModelSpec: spec, StoredMessages: stored, Messages: projected, MaskedUpTo: 1, MaskedAt: baseTime.Add(2 * time.Second),
		}); est.Source != ctxmod.EstimateSourceAnchored || est.Tokens >= 64500 {
			t.Fatalf("expected pre-anchor savings subtracted from 65000, got %+v", est)
		}
	})
}
