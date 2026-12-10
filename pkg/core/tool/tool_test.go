package tool_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/tool"
)

// TestInvariant_UnknownSideEffectNeverAutoReruns guards Issue #5 §3.2 invariant 2:
// only explicit SideEffectReadOnly is safe for concurrent read-only execution or
// automatic crash-recovery rerun; unknown, empty, and unrecognized values must all
// be treated conservatively as non-read-only and non-rerunnable.
func TestInvariant_UnknownSideEffectNeverAutoReruns(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		se            tool.SideEffect
		wantValid     bool
		wantReadOnly  bool
		wantAutoRerun bool
		wantEffective tool.SideEffect
	}{
		{"read_only", tool.SideEffectReadOnly, true, true, true, tool.SideEffectReadOnly},
		{"mutating", tool.SideEffectMutating, true, false, false, tool.SideEffectMutating},
		{"unknown", tool.SideEffectUnknown, true, false, false, tool.SideEffectUnknown},
		{"empty_zero_value", "", false, false, false, tool.SideEffectUnknown},
		{"typo_readonly", "readonly", false, false, false, tool.SideEffectUnknown},
		{"unrecognized_future", "external_network", false, false, false, tool.SideEffectUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.se.IsValid(); got != tc.wantValid {
				t.Errorf("IsValid() = %v, want %v", got, tc.wantValid)
			}
			if got := tc.se.IsReadOnly(); got != tc.wantReadOnly {
				t.Errorf("IsReadOnly() = %v, want %v", got, tc.wantReadOnly)
			}
			if got := tc.se.CanAutoRerun(); got != tc.wantAutoRerun {
				t.Errorf("CanAutoRerun() = %v, want %v", got, tc.wantAutoRerun)
			}
			if got := tc.se.Effective(); got != tc.wantEffective {
				t.Errorf("Effective() = %q, want %q", got, tc.wantEffective)
			}
		})
	}
}

func TestCallResultAndDefinitionImmutability(t *testing.T) {
	t.Parallel()

	call := tool.Call{
		ToolUseID: "call_1",
		ToolName:  "read",
		Input:     json.RawMessage(`{"path":"a.go"}`),
		SessionID: "sess_1",
		RunID:     "run_1",
		ActionID:  "act_1",
		StepNo:    2,
	}
	testkit.AssertJSONRoundtrip(t, call)

	callClone := call.Clone()
	callClone.Input[0] = 'X'
	if !bytes.Equal(call.Input, []byte(`{"path":"a.go"}`)) {
		t.Fatalf("Call.Clone mutated original input: %s", call.Input)
	}

	res := tool.Result{
		Output:      "patched",
		IsError:     false,
		EditDiffRef: "diff_123",
		Media:       &model.Media{MIME: "image/png", Data: []byte{1, 2, 3}},
		Metadata:    map[string]string{"bytes": "7"},
	}
	testkit.AssertJSONRoundtrip(t, res)

	resClone := res.Clone()
	resClone.Media.Data[0] = 99
	resClone.Metadata["bytes"] = "999"
	if res.Media.Data[0] != 1 || res.Metadata["bytes"] != "7" {
		t.Fatalf("Result.Clone mutated original fields: media=%v meta=%v", res.Media.Data, res.Metadata)
	}

	block := res.ToContentBlock("call_1", "edit")
	wantBlock := model.ContentBlock{
		Type:       model.BlockTypeToolResult,
		ToolUseID:  "call_1",
		ToolName:   "edit",
		ToolOutput: "patched",
		Media:      &model.Media{MIME: "image/png", Data: []byte{1, 2, 3}},
	}
	if !reflect.DeepEqual(block, wantBlock) {
		t.Fatalf("ToContentBlock mismatch:\n got: %#v\nwant: %#v", block, wantBlock)
	}
	block.Media.Data[1] = 88
	if res.Media.Data[1] != 2 {
		t.Fatalf("ToContentBlock shared Media buffer with Result: %v", res.Media.Data)
	}

	errRes := tool.Result{Output: "denied", IsError: true, Media: nil}
	errResClone := errRes.Clone()
	if !errResClone.IsError || errResClone.Media != nil || errResClone.Output != "denied" {
		t.Fatalf("Result.Clone(IsError=true, Media=nil) = %+v", errResClone)
	}
	errBlock := errRes.ToContentBlock("u1", "bash")
	wantErrBlock := model.ContentBlock{
		Type:       model.BlockTypeToolResult,
		ToolUseID:  "u1",
		ToolName:   "bash",
		ToolOutput: "denied",
		IsError:    true,
		Media:      nil,
	}
	if !reflect.DeepEqual(errBlock, wantErrBlock) {
		t.Fatalf("ToContentBlock(IsError=true, Media=nil) mismatch:\n got: %#v\nwant: %#v", errBlock, wantErrBlock)
	}

	def, err := tool.DefinitionOf(newStubTool("read", tool.SideEffectReadOnly, "{\n  \"type\": \"object\"\n}"))
	if err != nil {
		t.Fatalf("DefinitionOf error = %v", err)
	}
	testkit.AssertJSONRoundtrip(t, def)
	if err := def.Validate(); err != nil {
		t.Fatalf("Definition.Validate error = %v", err)
	}
	if err := (tool.Definition{Name: "bad name", SideEffect: tool.SideEffectReadOnly}).Validate(); !errors.Is(err, tool.ErrInvalidTool) {
		t.Fatalf("invalid Definition.Validate err = %v, want ErrInvalidTool", err)
	}
	var nilChanTool chanToolAndHook
	if _, err := tool.DefinitionOf(nilChanTool); !errors.Is(err, tool.ErrInvalidTool) {
		t.Fatalf("DefinitionOf(nil chan) err = %v, want ErrInvalidTool", err)
	}
	nonNilChanTool := make(chanToolAndHook)
	if got, err := tool.DefinitionOf(nonNilChanTool); err != nil || got.Name != "chan_tool" {
		t.Fatalf("DefinitionOf(non-nil chan) = (%+v, %v), want chan_tool", got, err)
	}
}

func TestResolveCallMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if meta, err := tool.ResolveCallMetadata(ctx, nil, tool.Call{}); !errors.Is(err, tool.ErrInvalidTool) || meta.SideEffect != tool.SideEffectUnknown {
		t.Fatalf("ResolveCallMetadata(nil) = (%+v, %v), want (unknown, ErrInvalidTool)", meta, err)
	}
	var nilChanTool chanToolAndHook
	if meta, err := tool.ResolveCallMetadata(ctx, nilChanTool, tool.Call{}); !errors.Is(err, tool.ErrInvalidTool) || meta.SideEffect != tool.SideEffectUnknown {
		t.Fatalf("ResolveCallMetadata(nil chan) = (%+v, %v), want (unknown, ErrInvalidTool)", meta, err)
	}

	staticMeta, err := tool.ResolveCallMetadata(ctx, newStubTool("read", tool.SideEffectReadOnly, pathSchema), tool.Call{ToolName: "read"})
	if err != nil || staticMeta != (tool.CallMetadata{SideEffect: tool.SideEffectReadOnly}) {
		t.Fatalf("static ResolveCallMetadata = (%+v, %v)", staticMeta, err)
	}

	// Dynamic classifier (e.g. call_mcp_tool) resolves target and conservative side_effect.
	classifyErr := errors.New("mcp parse failed")
	mcpTool := &classifiedStubTool{
		stubTool: newStubTool("call_mcp_tool", tool.SideEffectUnknown, ""),
		classifyFn: func(_ context.Context, call tool.Call) (tool.CallMetadata, error) {
			switch string(call.Input) {
			case `{"server":"docs","tool":"search"}`:
				return tool.CallMetadata{ResolvedTarget: "mcp:docs/search", SideEffect: tool.SideEffectReadOnly}, nil
			case `{"server":"docs","tool":"invalid_se"}`:
				return tool.CallMetadata{ResolvedTarget: "mcp:docs/invalid_se", SideEffect: tool.SideEffect("bogus")}, nil
			case `{"server":"bad"}`:
				return tool.CallMetadata{ResolvedTarget: "mcp:bad", SideEffect: tool.SideEffectReadOnly}, classifyErr
			default:
				return tool.CallMetadata{ResolvedTarget: "mcp:other", SideEffect: tool.SideEffectUnknown}, nil
			}
		},
	}

	cases := []struct {
		name    string
		input   string
		want    tool.CallMetadata
		wantErr error
	}{
		{
			name:  "allowlisted_readonly_mcp",
			input: `{"server":"docs","tool":"search"}`,
			want:  tool.CallMetadata{ResolvedTarget: "mcp:docs/search", SideEffect: tool.SideEffectReadOnly},
		},
		{
			name:  "invalid_classifier_side_effect_clamped_to_unknown",
			input: `{"server":"docs","tool":"invalid_se"}`,
			want:  tool.CallMetadata{ResolvedTarget: "mcp:docs/invalid_se", SideEffect: tool.SideEffectUnknown},
		},
		{
			name:    "classifier_error_forces_unknown",
			input:   `{"server":"bad"}`,
			want:    tool.CallMetadata{ResolvedTarget: "mcp:bad", SideEffect: tool.SideEffectUnknown},
			wantErr: classifyErr,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tool.ResolveCallMetadata(ctx, mcpTool, tool.Call{ToolName: "call_mcp_tool", Input: json.RawMessage(tc.input)})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("meta = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestResolveCallMetadata_MonotonicSideEffectLattice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name       string
		toolName   string
		staticSE   tool.SideEffect
		classifySE tool.SideEffect
		target     string
		wantSE     tool.SideEffect
		wantRerun  bool
	}{
		{
			name:       "static_mutating_cannot_downgrade_to_readonly",
			toolName:   "bash",
			staticSE:   tool.SideEffectMutating,
			classifySE: tool.SideEffectReadOnly,
			target:     "ls",
			wantSE:     tool.SideEffectMutating,
			wantRerun:  false,
		},
		{
			name:       "static_readonly_inherits_on_empty_classifier_side_effect",
			toolName:   "read",
			staticSE:   tool.SideEffectReadOnly,
			classifySE: "",
			target:     "/workspace/a.go",
			wantSE:     tool.SideEffectReadOnly,
			wantRerun:  true,
		},
		{
			name:       "static_mutating_inherits_on_empty_classifier_side_effect",
			toolName:   "memory_write",
			staticSE:   tool.SideEffectMutating,
			classifySE: "",
			target:     "global/notes.md",
			wantSE:     tool.SideEffectMutating,
			wantRerun:  false,
		},
		{
			name:       "static_unknown_stays_unknown_on_empty_classifier_side_effect",
			toolName:   "call_mcp_tool",
			staticSE:   tool.SideEffectUnknown,
			classifySE: "",
			target:     "mcp:s/t",
			wantSE:     tool.SideEffectUnknown,
			wantRerun:  false,
		},
		{
			name:       "static_readonly_can_escalate_to_mutating",
			toolName:   "read",
			staticSE:   tool.SideEffectReadOnly,
			classifySE: tool.SideEffectMutating,
			target:     "/workspace/a.go",
			wantSE:     tool.SideEffectMutating,
			wantRerun:  false,
		},
		{
			name:       "invalid_static_fails_closed_even_if_classifier_claims_readonly",
			toolName:   "broken",
			staticSE:   tool.SideEffect("bogus"),
			classifySE: tool.SideEffectReadOnly,
			target:     "x",
			wantSE:     tool.SideEffectUnknown,
			wantRerun:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clTool := &classifiedStubTool{
				stubTool: newStubTool(tc.toolName, tc.staticSE, ""),
				classifyFn: func(_ context.Context, _ tool.Call) (tool.CallMetadata, error) {
					return tool.CallMetadata{ResolvedTarget: tc.target, SideEffect: tc.classifySE}, nil
				},
			}
			got, err := tool.ResolveCallMetadata(ctx, clTool, tool.Call{ToolName: tc.toolName})
			if err != nil {
				t.Fatalf("ResolveCallMetadata err = %v", err)
			}
			want := tool.CallMetadata{ResolvedTarget: tc.target, SideEffect: tc.wantSE}
			if got != want {
				t.Fatalf("ResolveCallMetadata = %+v, want %+v", got, want)
			}
			if got.SideEffect.CanAutoRerun() != tc.wantRerun {
				t.Fatalf("CanAutoRerun() = %v, want %v", got.SideEffect.CanAutoRerun(), tc.wantRerun)
			}

			req := tool.PolicyRequest{
				Definition:          tool.Definition{Name: tc.toolName, SideEffect: tc.staticSE},
				EffectiveSideEffect: tc.classifySE,
			}
			if reqSE := req.ResolvedSideEffect(); reqSE != tc.wantSE {
				t.Fatalf("PolicyRequest.ResolvedSideEffect() = %q, want %q", reqSE, tc.wantSE)
			}
		})
	}
}
