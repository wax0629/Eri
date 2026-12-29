package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

type streamFuncProvider struct {
	name string
	fn   func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error)
}

func (p streamFuncProvider) Name() string { return p.name }
func (p streamFuncProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	return p.fn(ctx, req)
}

func newTestRequest(spec model.ModelSpec, thinking model.ThinkingLevel, meta map[string]string) *model.GenerateRequest {
	return &model.GenerateRequest{
		Model: spec, Messages: []model.Message{testkit.UserText("hello")},
		ThinkingLevel: thinking, Metadata: meta,
	}
}

func evText(s string) model.StreamEvent {
	return model.StreamEvent{Type: model.StreamEventTextDelta, Delta: s}
}
func evThink(s string) model.StreamEvent {
	return model.StreamEvent{Type: model.StreamEventThinkingDelta, Delta: s}
}
func evUsage(u *model.Usage) model.StreamEvent {
	return model.StreamEvent{Type: model.StreamEventUsage, Usage: u}
}
func evDone(r model.StopReason, u *model.Usage) model.StreamEvent {
	return model.StreamEvent{Type: model.StreamEventDone, StopReason: r, Usage: u}
}
func evToolStart(id, name, sig string) model.StreamEvent {
	return model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: id, ToolName: name, ThoughtSignature: sig}
}
func evToolDelta(id, delta string) model.StreamEvent {
	return model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: id, Delta: delta}
}
func evToolEnd(id, name, rawJSON, sig string) model.StreamEvent {
	var in json.RawMessage
	if rawJSON != "" {
		in = json.RawMessage(rawJSON)
	}
	return model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: id, ToolName: name, ToolInput: in, ThoughtSignature: sig}
}
func evReplay(events ...model.StreamEvent) *model.ReplayProvider {
	return model.NewReplayProvider([]model.ReplayTurn{{Events: events}})
}

func assertCostNear(t *testing.T, got model.Cost, wantStatus model.CostStatus, wantUSD *float64) {
	t.Helper()
	if got.Status != wantStatus {
		t.Fatalf("Cost.Status = %q, want %q (cost=%+v)", got.Status, wantStatus, got)
	}
	if !got.IsValid() {
		t.Fatalf("Cost is invalid: %+v", got)
	}
	if wantUSD == nil {
		if got.CostUSD != nil {
			t.Fatalf("Cost.CostUSD = %v, want nil", *got.CostUSD)
		}
		return
	}
	if got.CostUSD == nil || math.IsNaN(*got.CostUSD) || math.IsInf(*got.CostUSD, 0) || math.Abs(*got.CostUSD-*wantUSD) > 1e-9 {
		t.Fatalf("Cost.CostUSD = %v, want %.9f", got.CostUSD, *wantUSD)
	}
}

func TestConsumeProviderStream_BlockOrderAndEventBusBroadcast(t *testing.T) {
	t.Parallel()

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	spec.Pricing = testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.3, 3.75, 15.0)
	uMid := testkit.UsageWithCache(100, 50, 0, 10, 5)
	uFinal := testkit.UsageWithCache(1000, 2000, 500, 400, 100)

	events := []model.StreamEvent{
		evThink("plan "), evUsage(uMid), evThink("step 1"),
		{Type: model.StreamEventThinkingSignature, Signature: "sig_think_1"},
		{Type: model.StreamEventRedactedThinking, RedactedData: "opaque_blob_1"},
		evText("Hel"), evUsage(uMid), evText("lo"),
		evToolStart("call_1", "read", ""),
		evToolStart("call_2", "grep", "gsig_2"),
		evToolDelta("call_1", `{"path":`),
		evToolDelta("call_2", `{"q":"draft"}`),
		evToolDelta("call_1", `"main.go"}`),
		evToolEnd("call_1", "read", "", ""),
		evToolEnd("call_2", "grep", `{"q":"final"}`, "gsig_2"),
		evText("Done."),
		evDone(model.StopReasonToolUse, uFinal),
	}

	bus := core.NewEventBus()
	t.Cleanup(func() { _ = bus.Close() })
	sub, err := bus.Subscribe(context.Background(), core.SubscribeOptions{SessionID: "sess_1"})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	res, err := core.ConsumeProviderStream(context.Background(), core.StreamStepInput{
		Provider: evReplay(events...), Request: newTestRequest(spec, model.ThinkingLevelHigh, nil),
		Events: bus, SessionID: "sess_1", RunID: "run_1", StepNo: 2,
	})
	if err != nil || res.Err != nil {
		t.Fatalf("ConsumeProviderStream = (err=%v, res.Err=%v), want nil", err, res.Err)
	}

	wantBlocks := []model.ContentBlock{
		testkit.ThinkingBlock("plan step 1", "sig_think_1"),
		testkit.RedactedThinkingBlock("opaque_blob_1"),
		testkit.TextBlock("Hello"),
		testkit.ToolUseBlock("call_1", "read", `{"path":"main.go"}`),
		testkit.WithSignatures(testkit.ToolUseBlock("call_2", "grep", `{"q":"final"}`), "", "gsig_2"),
		testkit.TextBlock("Done."),
	}
	if !reflect.DeepEqual(res.Message.Content, wantBlocks) {
		t.Fatalf("Content =\n%#v\nwant\n%#v", res.Message.Content, wantBlocks)
	}
	if res.Message.Role != model.RoleAssistant || res.Message.Provider != spec.Provider ||
		res.Message.WireAPI != spec.WireAPI || res.Message.Model != spec.Model ||
		res.Message.ThinkingLevel != model.ThinkingLevelHigh || res.Message.StopReason != model.StopReasonToolUse ||
		res.Message.ErrorMessage != "" || !reflect.DeepEqual(res.Message.Usage, uFinal) {
		t.Fatalf("unexpected Message metadata/usage: %+v", res.Message)
	}
	for i, wantEv := range events {
		gotEv := <-sub.Events()
		if gotEv.Type != core.EventStreamEvent || gotEv.SessionID != "sess_1" ||
			gotEv.RunID != "run_1" || gotEv.StepNo != 2 || gotEv.Stream == nil || gotEv.Stream.Type != wantEv.Type {
			t.Fatalf("bus event[%d] = %+v, want stream type %q", i, gotEv, wantEv.Type)
		}
	}
}

func TestConsumeProviderStream_LengthTruncationPreservesIncompleteToolUse(t *testing.T) {
	t.Parallel()
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	cases := []struct {
		name       string
		events     []model.StreamEvent
		wantBlocks []model.ContentBlock
	}{
		{
			name: "truncated_tool_use_without_end_preserved_with_valid_json",
			events: []model.StreamEvent{
				evText("writing file"),
				evToolStart("toolu_trunc", "write", "ts_1"),
				evToolDelta("toolu_trunc", `{"path":"big.go","content":"unclosed`),
				evDone(model.StopReasonLength, nil),
			},
			wantBlocks: []model.ContentBlock{
				testkit.TextBlock("writing file"),
				testkit.WithSignatures(testkit.ToolUseBlock("toolu_trunc", "write", `{}`), "", "ts_1"),
			},
		},
		{
			name: "complete_and_truncated_tools_keep_order",
			events: []model.StreamEvent{
				evToolStart("call_ok", "read", ""), evToolDelta("call_ok", `{"path":"a.go"}`),
				evToolStart("call_cut", "edit", ""), evToolDelta("call_cut", `{"path":"b.go","old":`),
				evDone(model.StopReasonLength, nil),
			},
			wantBlocks: []model.ContentBlock{
				testkit.ToolUseBlock("call_ok", "read", `{"path":"a.go"}`),
				testkit.ToolUseBlock("call_cut", "edit", `{}`),
			},
		},
		{
			name:       "pure_text_length_truncation",
			events:     []model.StreamEvent{evText("partial answer"), evDone(model.StopReasonLength, nil)},
			wantBlocks: []model.ContentBlock{testkit.TextBlock("partial answer")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := core.ConsumeProviderStream(context.Background(), core.StreamStepInput{
				Provider: evReplay(tc.events...), Request: newTestRequest(spec, "", nil),
			})
			if err != nil || res.Err != nil || res.Message.StopReason != model.StopReasonLength {
				t.Fatalf("got (stop=%q, resErr=%v, err=%v), want (length, nil, nil)", res.Message.StopReason, res.Err, err)
			}
			if !reflect.DeepEqual(res.Message.Content, tc.wantBlocks) {
				t.Fatalf("Content = %#v, want %#v", res.Message.Content, tc.wantBlocks)
			}
			if _, err := json.Marshal(res.Message); err != nil {
				t.Fatalf("json.Marshal(res.Message) failed: %v", err)
			}
		})
	}
}

func TestConsumeProviderStream_UsageCumulativeSnapshotAndCostInvariant(t *testing.T) {
	t.Parallel()

	configured := testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.3, 3.75, 15.0)
	estimated := testkit.Pricing(model.PricingSourceEstimated, 2.0, 0.2, 2.5, 10.0)
	missingCacheWrite := &model.Pricing{
		Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(3.0),
		CacheReadPer1M: testkit.Ptr(0.3), OutputPer1M: testkit.Ptr(15.0),
	}

	u1 := testkit.UsageWithCache(200, 100, 0, 50, 0)
	u2 := testkit.UsageWithCache(600, 1000, 200, 200, 50)
	uFinal := testkit.UsageWithCache(1000, 2000, 500, 400, 100)
	wantExactUSD := 0.012975 // (1000*3 + 2000*0.3 + 500*3.75 + 400*15 + 100*15) / 1e6
	wantEstUSD := 0.0044     // (600*2 + 1000*0.2 + 200*2.5 + 200*10 + 50*10) / 1e6

	cases := []struct {
		name        string
		pricing     *model.Pricing
		meta        map[string]string
		events      []model.StreamEvent
		wantUsage   *model.Usage
		wantStatus  model.CostStatus
		wantUSD     *float64
		wantPurpose model.UsagePurpose
	}{
		{
			name: "cumulative_snapshots_overwrite_not_summed_exact_cost", pricing: configured,
			events:    []model.StreamEvent{evUsage(u1), evText("ok"), evUsage(u2), evDone(model.StopReasonStop, uFinal)},
			wantUsage: uFinal, wantStatus: model.CostStatusExact, wantUSD: &wantExactUSD, wantPurpose: model.UsagePurposeMain,
		},
		{
			name: "compaction_purpose_and_estimated_cost", pricing: estimated,
			meta:      map[string]string{model.MetadataKeyPurpose: string(model.UsagePurposeCompaction)},
			events:    []model.StreamEvent{evUsage(u1), evUsage(u2), evDone(model.StopReasonStop, nil)},
			wantUsage: u2, wantStatus: model.CostStatusEstimated, wantUSD: &wantEstUSD, wantPurpose: model.UsagePurposeCompaction,
		},
		{
			name: "invariant6_nil_pricing_yields_unknown_never_zero", pricing: nil,
			events:    []model.StreamEvent{evUsage(uFinal), evDone(model.StopReasonStop, nil)},
			wantUsage: uFinal, wantStatus: model.CostStatusUnknown, wantPurpose: model.UsagePurposeMain,
		},
		{
			name: "invariant6_nil_usage_yields_unknown_never_zero", pricing: configured,
			events:    []model.StreamEvent{evText("no usage"), evDone(model.StopReasonStop, nil)},
			wantUsage: nil, wantStatus: model.CostStatusUnknown, wantPurpose: model.UsagePurposeMain,
		},
		{
			name: "invariant6_missing_rate_on_nonzero_bucket_yields_unknown", pricing: missingCacheWrite,
			events:    []model.StreamEvent{evUsage(uFinal), evDone(model.StopReasonStop, nil)},
			wantUsage: uFinal, wantStatus: model.CostStatusUnknown, wantPurpose: model.UsagePurposeMain,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
			spec.Pricing = tc.pricing

			res, err := core.ConsumeProviderStream(context.Background(), core.StreamStepInput{
				Provider: evReplay(tc.events...), Request: newTestRequest(spec, "", tc.meta),
			})
			if err != nil {
				t.Fatalf("ConsumeProviderStream: %v", err)
			}
			if !reflect.DeepEqual(res.Message.Usage, tc.wantUsage) ||
				!reflect.DeepEqual(res.UsageRecord.Usage, tc.wantUsage) || res.UsageRecord.Purpose != tc.wantPurpose {
				t.Fatalf("usage mismatch: msg=%+v rec=%+v want=(%q, %+v)", res.Message.Usage, res.UsageRecord, tc.wantPurpose, tc.wantUsage)
			}
			assertCostNear(t, res.Cost, tc.wantStatus, tc.wantUSD)
			assertCostNear(t, res.UsageRecord.Cost, tc.wantStatus, tc.wantUSD)

			if res.Message.Usage != nil && res.UsageRecord.Usage != nil {
				res.Message.Usage.OutputTokens = 999999
				if res.UsageRecord.Usage.OutputTokens == 999999 {
					t.Fatal("Message.Usage aliases UsageRecord.Usage")
				}
			}
		})
	}
}

func TestStreamAccumulator_SignaturesToolsAndDirectFinalize(t *testing.T) {
	t.Parallel()

	t.Run("signature_only_multi_thinking_gemini_and_tool_fallbacks", func(t *testing.T) {
		t.Parallel()
		acc := core.NewStreamAccumulator(newTestRequest(testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro"), "", nil))
		for _, ev := range []model.StreamEvent{
			{Type: model.StreamEventThinkingSignature, Signature: "sig_only_0"},
			evThink("t1"),
			{Type: model.StreamEventThinkingSignature, Signature: "sig_1", ThoughtSignature: "gsig_1"},
			evThink("t2"),
			{Type: model.StreamEventThinkingSignature, ThoughtSignature: "gsig_2"},
			evText(""), // no-op ignored
			{Type: model.StreamEventTextDelta, Delta: "ans", ThoughtSignature: "gsig_txt"},
			{Type: model.StreamEventTextDelta, Delta: "wer", ThoughtSignature: "gsig_txt"},
			evToolStart("c1", "", ""), evToolStart("c1", "read", ""), // backfill name
			evToolDelta("", `{"k":1}`), // empty ID routes to activeTool
			evToolEnd("c1", "", "", ""),
			evToolEnd("c2", "ping", `{}`, ""), // end without start
			evDone(model.StopReasonToolUse, nil),
			evText("ignored post-done"),
		} {
			acc.Apply(ev)
		}
		want := []model.ContentBlock{
			testkit.ThinkingBlock("", "sig_only_0"),
			testkit.WithSignatures(testkit.ThinkingBlock("t1", "sig_1"), "sig_1", "gsig_1"),
			testkit.GeminiThinkingBlock("t2", "gsig_2"),
			testkit.WithSignatures(testkit.TextBlock("answer"), "", "gsig_txt"),
			testkit.ToolUseBlock("c1", "read", `{"k":1}`),
			testkit.ToolUseBlock("c2", "ping", `{}`),
		}
		if got := acc.Finalize().Message.Content; !reflect.DeepEqual(got, want) {
			t.Fatalf("Content =\n%#v\nwant\n%#v", got, want)
		}
	})

	t.Run("gemini_signature_boundaries_preserve_order_and_empty_text_parts", func(t *testing.T) {
		t.Parallel()
		spec := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
		cases := []struct {
			name   string
			events []model.StreamEvent
			want   []model.ContentBlock
		}{
			{
				name: "thinking_signature_never_backfills_across_intervening_text",
				events: []model.StreamEvent{
					evThink("old"),
					evText("answer"),
					{Type: model.StreamEventThinkingSignature, ThoughtSignature: "gsig_tail"},
					evDone(model.StopReasonStop, nil),
				},
				want: []model.ContentBlock{
					testkit.ThinkingBlock("old", ""),
					testkit.TextBlock("answer"),
					testkit.GeminiThinkingBlock("", "gsig_tail"),
				},
			},
			{
				name: "empty_text_thought_signature_stays_separate_while_nonempty_continuation_merges",
				events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "hi", ThoughtSignature: "sig_txt_1"},
					evText("bye"),
					{Type: model.StreamEventTextDelta, Delta: "", ThoughtSignature: "sig_txt_empty"},
					evText("```go\n"),
					{Type: model.StreamEventTextDelta, Delta: "ok\n```", ThoughtSignature: "sig_code_end"},
					evDone(model.StopReasonStop, nil),
				},
				want: []model.ContentBlock{
					testkit.WithSignatures(testkit.TextBlock("hi"), "", "sig_txt_1"),
					testkit.TextBlock("bye"),
					testkit.WithSignatures(testkit.TextBlock(""), "", "sig_txt_empty"),
					testkit.WithSignatures(testkit.TextBlock("```go\nok\n```"), "", "sig_code_end"),
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				acc := core.NewStreamAccumulator(newTestRequest(spec, "", nil))
				for _, ev := range tc.events {
					acc.Apply(ev)
				}
				if got := acc.Finalize().Message.Content; !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("Content =\n%#v\nwant\n%#v", got, tc.want)
				}
			})
		}
	})

	t.Run("unterminated_direct_finalize_never_becomes_stop", func(t *testing.T) {
		t.Parallel()
		acc := core.NewStreamAccumulator(nil)
		acc.Apply(evText("partial"))
		res := acc.Finalize()
		if res.Message.StopReason != model.StopReasonError || !errors.Is(res.Err, core.ErrStreamClosedBeforeDone) {
			t.Fatalf("got (stop=%q, err=%v), want (error, ErrStreamClosedBeforeDone)", res.Message.StopReason, res.Err)
		}
	})
}

func TestConsumeProviderStream_ErrorsAbortAndPrematureClose(t *testing.T) {
	t.Parallel()

	spec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")
	rateLimitErr := &model.ProviderError{Kind: model.ProviderErrorRateLimited, Provider: "openai", StatusCode: 429, Message: "slow down"}
	partialUsage := testkit.UsageNoCache(120, 30, 0)

	t.Run("invalid_inputs_return_error", func(t *testing.T) {
		t.Parallel()
		var typedNil *model.ReplayProvider
		req := newTestRequest(spec, "", nil)
		for _, in := range []core.StreamStepInput{{Request: req}, {Provider: typedNil, Request: req}, {Provider: evReplay()}} {
			if _, err := core.ConsumeProviderStream(context.Background(), in); !errors.Is(err, core.ErrInvalidStreamInput) {
				t.Fatalf("ConsumeProviderStream(%+v) err = %v, want ErrInvalidStreamInput", in, err)
			}
		}
	})

	cases := []struct {
		name        string
		canceled    bool
		provider    model.Provider
		wantStop    model.StopReason
		wantErrIs   error
		wantErrMsg  string
		wantText    string
		wantUsage   *model.Usage
		checkRatePE bool
	}{
		{
			name: "pre_stream_provider_error", provider: model.NewReplayProvider([]model.ReplayTurn{{Err: rateLimitErr}}),
			wantStop: model.StopReasonError, wantErrIs: model.ErrProviderRateLimited, checkRatePE: true,
		},
		{
			name: "pre_stream_ctx_canceled", canceled: true, provider: evReplay(evDone(model.StopReasonStop, nil)),
			wantStop: model.StopReasonAborted, wantErrIs: context.Canceled,
		},
		{
			name: "pre_stream_deadline_exceeded", provider: model.NewReplayProvider([]model.ReplayTurn{{Err: context.DeadlineExceeded}}),
			wantStop: model.StopReasonAborted, wantErrIs: context.DeadlineExceeded,
		},
		{
			name: "nil_stream_channel",
			provider: streamFuncProvider{name: "nilch", fn: func(context.Context, *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				return nil, nil
			}},
			wantStop: model.StopReasonError, wantErrIs: core.ErrStreamError,
		},
		{
			name: "mid_stream_error_event_typed_err_preserves_partial",
			provider: evReplay(evText("partial "), evUsage(partialUsage), model.StreamEvent{
				Type: model.StreamEventError, Error: "upstream 429", Err: rateLimitErr,
			}),
			wantStop: model.StopReasonError, wantErrIs: model.ErrProviderRateLimited,
			wantErrMsg: "upstream 429", wantText: "partial ", wantUsage: partialUsage, checkRatePE: true,
		},
		{
			name:     "mid_stream_error_event_string_only_jsonl",
			provider: evReplay(model.StreamEvent{Type: model.StreamEventError, Error: "overloaded"}),
			wantStop: model.StopReasonError, wantErrIs: core.ErrStreamError, wantErrMsg: "overloaded",
		},
		{
			name:     "mid_stream_error_event_canceled",
			provider: evReplay(model.StreamEvent{Type: model.StreamEventError, Error: "user canceled", Err: context.Canceled}),
			wantStop: model.StopReasonAborted, wantErrIs: context.Canceled, wantErrMsg: "user canceled",
		},
		{
			name:     "done_event_error_stop_reason_gemini_safety",
			provider: evReplay(model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonError, Error: "gemini prompt blocked: SAFETY"}),
			wantStop: model.StopReasonError, wantErrIs: core.ErrStreamError, wantErrMsg: "gemini prompt blocked: SAFETY",
		},
		{
			name:     "done_event_aborted_stop_reason",
			provider: evReplay(model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonAborted, Error: "cancelled"}),
			wantStop: model.StopReasonAborted, wantErrIs: context.Canceled, wantErrMsg: "cancelled",
		},
		{
			name: "done_event_empty_stop_reason_never_stop", provider: evReplay(evDone("", nil)),
			wantStop: model.StopReasonError, wantErrIs: core.ErrStreamError,
		},
		{
			name: "premature_close_before_done_never_stop",
			provider: model.NewReplayProvider([]model.ReplayTurn{{
				CutAfter: 2,
				Events:   []model.StreamEvent{evText("halfway"), evUsage(partialUsage), evDone(model.StopReasonStop, nil)},
			}}),
			wantStop: model.StopReasonError, wantErrIs: core.ErrStreamClosedBeforeDone,
			wantErrMsg: "stream closed before done event", wantText: "halfway", wantUsage: partialUsage,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			if tc.canceled {
				cancel()
			}
			defer cancel()

			res, err := core.ConsumeProviderStream(ctx, core.StreamStepInput{
				Provider: tc.provider, Request: newTestRequest(spec, "", nil),
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Message.StopReason != tc.wantStop || !errors.Is(res.Err, tc.wantErrIs) {
				t.Fatalf("got (stop=%q, err=%v), want (%q, %v)", res.Message.StopReason, res.Err, tc.wantStop, tc.wantErrIs)
			}
			if tc.checkRatePE {
				var pe *model.ProviderError
				if !errors.As(res.Err, &pe) || pe.StatusCode != 429 {
					t.Fatalf("errors.As(ProviderError) failed: %v", res.Err)
				}
			}
			if tc.wantErrMsg != "" && res.Message.ErrorMessage != tc.wantErrMsg {
				t.Fatalf("ErrorMessage = %q, want %q", res.Message.ErrorMessage, tc.wantErrMsg)
			}
			if tc.wantText != "" && (len(res.Message.Content) != 1 || res.Message.Content[0].Text != tc.wantText) {
				t.Fatalf("Content = %+v, want text %q", res.Message.Content, tc.wantText)
			}
			if tc.wantUsage != nil && !reflect.DeepEqual(res.Message.Usage, tc.wantUsage) {
				t.Fatalf("Usage = %+v, want %+v", res.Message.Usage, tc.wantUsage)
			}
		})
	}

	t.Run("mid_stream_ctx_cancel_preserves_partial_and_streams_realtime", func(t *testing.T) {
		t.Parallel()
		bus := core.NewEventBus()
		t.Cleanup(func() { _ = bus.Close() })
		sub, err := bus.Subscribe(context.Background(), core.SubscribeOptions{})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		t.Cleanup(func() { _ = sub.Close() })

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		prov := streamFuncProvider{name: "blocking", fn: func(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			ch := make(chan model.StreamEvent)
			go func() {
				defer close(ch)
				ch <- evText("chunk1")
				ch <- evUsage(partialUsage)
				<-ctx.Done()
			}()
			return ch, nil
		}}

		doneCh := make(chan core.StreamStepResult, 1)
		go func() {
			res, callErr := core.ConsumeProviderStream(ctx, core.StreamStepInput{
				Provider: prov, Request: newTestRequest(spec, "", nil), Events: bus, SessionID: "s1", RunID: "r1", StepNo: 1,
			})
			if callErr != nil {
				t.Errorf("ConsumeProviderStream: %v", callErr)
			}
			doneCh <- res
		}()

		ev1, ev2 := <-sub.Events(), <-sub.Events()
		if ev1.Stream == nil || ev1.Stream.Delta != "chunk1" || ev2.Stream == nil || ev2.Stream.Type != model.StreamEventUsage {
			t.Fatalf("unexpected real-time events: %+v, %+v", ev1, ev2)
		}
		cancel()

		res := <-doneCh
		if res.Message.StopReason != model.StopReasonAborted || !errors.Is(res.Err, context.Canceled) {
			t.Fatalf("got (stop=%q, err=%v), want (aborted, context.Canceled)", res.Message.StopReason, res.Err)
		}
		if len(res.Message.Content) != 1 || res.Message.Content[0].Text != "chunk1" || !reflect.DeepEqual(res.Message.Usage, partialUsage) {
			t.Fatalf("partial state lost on cancel: msg=%+v", res.Message)
		}
	})
}

func TestConsumeProviderStream_EventBusResilienceAndRecordingRoundTrip(t *testing.T) {
	t.Parallel()
	spec := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4o-mini")

	t.Run("closed_bus_and_invalid_tool_input_broadcast_do_not_break_stream", func(t *testing.T) {
		t.Parallel()
		// Open bus: invalid ToolInput in ToolUseEnd is sanitized for EventBus and normalized to {}.
		openBus := core.NewEventBus()
		t.Cleanup(func() { _ = openBus.Close() })
		sub, err := openBus.Subscribe(context.Background(), core.SubscribeOptions{})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		t.Cleanup(func() { _ = sub.Close() })

		stream := []model.StreamEvent{
			evText("ok"), evToolStart("t1", "echo", ""),
			evToolEnd("t1", "echo", `{bad`, ""), evDone(model.StopReasonStop, nil),
		}
		res, err := core.ConsumeProviderStream(context.Background(), core.StreamStepInput{
			Provider: evReplay(stream...), Request: newTestRequest(spec, "", nil), Events: openBus,
		})
		if err != nil || res.Err != nil || res.Message.StopReason != model.StopReasonStop {
			t.Fatalf("openBus got (res=%+v, err=%v)", res, err)
		}
		for i := range stream {
			if got := <-sub.Events(); got.Stream == nil || got.Stream.Type != stream[i].Type {
				t.Fatalf("bus event[%d] = %+v, want %q", i, got, stream[i].Type)
			}
		}

		// Closed bus: ErrEventBusClosed never interrupts stream consumption.
		_ = openBus.Close()
		res2, err := core.ConsumeProviderStream(context.Background(), core.StreamStepInput{
			Provider: evReplay(stream...), Request: newTestRequest(spec, "", nil), Events: openBus,
		})
		want := []model.ContentBlock{testkit.TextBlock("ok"), testkit.ToolUseBlock("t1", "echo", `{}`)}
		if err != nil || res2.Err != nil || !reflect.DeepEqual(res2.Message.Content, want) {
			t.Fatalf("closedBus got (res=%+v, err=%v), want %#v", res2, err, want)
		}
	})

	t.Run("recording_provider_flushes_jsonl_before_return", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		rec, err := model.NewRecordingProvider(evReplay(evText("recorded"), evDone(model.StopReasonStop, nil)), &buf)
		if err != nil {
			t.Fatalf("NewRecordingProvider: %v", err)
		}
		res, err := core.ConsumeProviderStream(context.Background(), core.StreamStepInput{
			Provider: rec, Request: newTestRequest(spec, "", nil),
		})
		if err != nil || res.Message.StopReason != model.StopReasonStop {
			t.Fatalf("got (res=%+v, err=%v)", res, err)
		}
		turns, err := model.ParseReplayJSONL(&buf)
		if err != nil || len(turns) != 1 || len(turns[0].Events) != 2 {
			t.Fatalf("ParseReplayJSONL = (%+v, %v), want 1 recorded turn with 2 events", turns, err)
		}
	})
}

func TestConsumeProviderStream_TTFTMs(t *testing.T) {
	t.Parallel()
	spec := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5")
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		provider model.Provider
		offsets  []time.Duration
		wantNil  bool
		wantMs   int64
	}{
		{
			name:     "first_nonempty_text_delta_skips_usage_and_empty_delta",
			provider: evReplay(evUsage(testkit.UsageNoCache(10, 0, 0)), evText(""), evText("hello"), evText(" world"), evDone(model.StopReasonStop, nil)),
			offsets:  []time.Duration{0, 145 * time.Millisecond, 500 * time.Millisecond}, wantMs: 145,
		},
		{
			name:     "first_nonempty_thinking_delta_wins_before_text",
			provider: evReplay(evThink(""), evThink("plan"), evText("answer"), evDone(model.StopReasonStop, nil)),
			offsets:  []time.Duration{0, 82 * time.Millisecond, 300 * time.Millisecond}, wantMs: 82,
		},
		{
			name:     "tool_use_start_records_ttft",
			provider: evReplay(evToolStart("call_1", "read", ""), evToolDelta("call_1", `{"path":"a.go"}`), evToolEnd("call_1", "read", "", ""), evDone(model.StopReasonToolUse, nil)),
			offsets:  []time.Duration{0, 210 * time.Millisecond}, wantMs: 210,
		},
		{
			name:     "tool_use_end_without_start_records_ttft",
			provider: evReplay(evToolEnd("call_2", "ping", `{}`, ""), evDone(model.StopReasonToolUse, nil)),
			offsets:  []time.Duration{0, 64 * time.Millisecond}, wantMs: 64,
		},
		{
			name:     "negative_clock_skew_clamped_to_zero",
			provider: evReplay(evText("hi"), evDone(model.StopReasonStop, nil)),
			offsets:  []time.Duration{0, -50 * time.Millisecond}, wantMs: 0,
		},
		{
			name:     "mid_stream_error_after_delta_preserves_ttft",
			provider: evReplay(evText("partial"), model.StreamEvent{Type: model.StreamEventError, Error: "boom"}),
			offsets:  []time.Duration{0, 95 * time.Millisecond}, wantMs: 95,
		},
		{
			name:     "done_without_deltas_yields_nil",
			provider: evReplay(evUsage(testkit.UsageNoCache(10, 0, 0)), evDone(model.StopReasonStop, nil)),
			offsets:  []time.Duration{0, 100 * time.Millisecond}, wantNil: true,
		},
		{
			name:     "immediate_stream_error_yields_nil",
			provider: evReplay(model.StreamEvent{Type: model.StreamEventError, Error: "upstream fail"}),
			offsets:  []time.Duration{0, 100 * time.Millisecond}, wantNil: true,
		},
		{
			name:     "provider_stream_error_yields_nil",
			provider: model.NewReplayProvider([]model.ReplayTurn{{Err: model.ErrProviderRateLimited}}),
			offsets:  []time.Duration{0, 100 * time.Millisecond}, wantNil: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			idx := 0
			clock := func() time.Time {
				if idx < len(tc.offsets) {
					off := tc.offsets[idx]
					idx++
					return base.Add(off)
				}
				return base.Add(tc.offsets[len(tc.offsets)-1])
			}
			res, err := core.ConsumeProviderStream(context.Background(), core.StreamStepInput{
				Provider: tc.provider,
				Request:  newTestRequest(spec, "", nil),
				Clock:    clock,
			})
			if err != nil {
				t.Fatalf("ConsumeProviderStream: %v", err)
			}
			if tc.wantNil {
				if res.TTFTMs != nil {
					t.Fatalf("TTFTMs = %d, want nil", *res.TTFTMs)
				}
				return
			}
			if res.TTFTMs == nil || *res.TTFTMs != tc.wantMs {
				t.Fatalf("TTFTMs = %v, want %d", res.TTFTMs, tc.wantMs)
			}
		})
	}
}
