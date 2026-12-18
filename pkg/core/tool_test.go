package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

// TestInvariant_UnknownSideEffectNeverAutoReruns guards Issue #5 §3.2 invariant 2:
// only explicit SideEffectReadOnly is safe for concurrent read-only execution or
// automatic crash-recovery rerun; unknown, empty, and unrecognized values must all
// be treated conservatively as non-read-only and non-rerunnable.
func TestInvariant_UnknownSideEffectNeverAutoReruns(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		se            core.SideEffect
		wantValid     bool
		wantReadOnly  bool
		wantAutoRerun bool
		wantEffective core.SideEffect
	}{
		{"read_only", core.SideEffectReadOnly, true, true, true, core.SideEffectReadOnly},
		{"mutating", core.SideEffectMutating, true, false, false, core.SideEffectMutating},
		{"unknown", core.SideEffectUnknown, true, false, false, core.SideEffectUnknown},
		{"empty_zero_value", "", false, false, false, core.SideEffectUnknown},
		{"typo_readonly", "readonly", false, false, false, core.SideEffectUnknown},
		{"unrecognized_future", "external_network", false, false, false, core.SideEffectUnknown},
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

	call := core.Call{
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

	res := core.Result{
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

	errRes := core.Result{Output: "denied", IsError: true, Media: nil}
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

	def, err := core.DefinitionOf(newStubTool("read", core.SideEffectReadOnly, "{\n  \"type\": \"object\"\n}"))
	if err != nil {
		t.Fatalf("DefinitionOf error = %v", err)
	}
	testkit.AssertJSONRoundtrip(t, def)
	if err := def.Validate(); err != nil {
		t.Fatalf("Definition.Validate error = %v", err)
	}
	if err := (core.Definition{Name: "bad name", SideEffect: core.SideEffectReadOnly}).Validate(); !errors.Is(err, core.ErrInvalidTool) {
		t.Fatalf("invalid Definition.Validate err = %v, want ErrInvalidTool", err)
	}
	var nilChanTool chanToolAndHook
	if _, err := core.DefinitionOf(nilChanTool); !errors.Is(err, core.ErrInvalidTool) {
		t.Fatalf("DefinitionOf(nil chan) err = %v, want ErrInvalidTool", err)
	}
	nonNilChanTool := make(chanToolAndHook)
	if got, err := core.DefinitionOf(nonNilChanTool); err != nil || got.Name != "chan_tool" {
		t.Fatalf("DefinitionOf(non-nil chan) = (%+v, %v), want chan_tool", got, err)
	}
}

func TestResolveCallMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if meta, err := core.ResolveCallMetadata(ctx, nil, core.Call{}); !errors.Is(err, core.ErrInvalidTool) || meta.SideEffect != core.SideEffectUnknown {
		t.Fatalf("ResolveCallMetadata(nil) = (%+v, %v), want (unknown, ErrInvalidTool)", meta, err)
	}
	var nilChanTool chanToolAndHook
	if meta, err := core.ResolveCallMetadata(ctx, nilChanTool, core.Call{}); !errors.Is(err, core.ErrInvalidTool) || meta.SideEffect != core.SideEffectUnknown {
		t.Fatalf("ResolveCallMetadata(nil chan) = (%+v, %v), want (unknown, ErrInvalidTool)", meta, err)
	}

	staticMeta, err := core.ResolveCallMetadata(ctx, newStubTool("read", core.SideEffectReadOnly, pathSchema), core.Call{ToolName: "read"})
	if err != nil || staticMeta != (core.CallMetadata{SideEffect: core.SideEffectReadOnly}) {
		t.Fatalf("static ResolveCallMetadata = (%+v, %v)", staticMeta, err)
	}

	// Dynamic classifier (e.g. call_mcp_tool) resolves target and conservative side_effect.
	classifyErr := errors.New("mcp parse failed")
	mcpTool := &classifiedStubTool{
		stubTool: newStubTool("call_mcp_tool", core.SideEffectUnknown, ""),
		classifyFn: func(_ context.Context, call core.Call) (core.CallMetadata, error) {
			switch string(call.Input) {
			case `{"server":"docs","tool":"search"}`:
				return core.CallMetadata{ResolvedTarget: "mcp:docs/search", SideEffect: core.SideEffectReadOnly}, nil
			case `{"server":"docs","tool":"invalid_se"}`:
				return core.CallMetadata{ResolvedTarget: "mcp:docs/invalid_se", SideEffect: core.SideEffect("bogus")}, nil
			case `{"server":"bad"}`:
				return core.CallMetadata{ResolvedTarget: "mcp:bad", SideEffect: core.SideEffectReadOnly}, classifyErr
			default:
				return core.CallMetadata{ResolvedTarget: "mcp:other", SideEffect: core.SideEffectUnknown}, nil
			}
		},
	}

	cases := []struct {
		name    string
		input   string
		want    core.CallMetadata
		wantErr error
	}{
		{
			name:  "allowlisted_readonly_mcp",
			input: `{"server":"docs","tool":"search"}`,
			want:  core.CallMetadata{ResolvedTarget: "mcp:docs/search", SideEffect: core.SideEffectReadOnly},
		},
		{
			name:  "invalid_classifier_side_effect_clamped_to_unknown",
			input: `{"server":"docs","tool":"invalid_se"}`,
			want:  core.CallMetadata{ResolvedTarget: "mcp:docs/invalid_se", SideEffect: core.SideEffectUnknown},
		},
		{
			name:    "classifier_error_forces_unknown",
			input:   `{"server":"bad"}`,
			want:    core.CallMetadata{ResolvedTarget: "mcp:bad", SideEffect: core.SideEffectUnknown},
			wantErr: classifyErr,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := core.ResolveCallMetadata(ctx, mcpTool, core.Call{ToolName: "call_mcp_tool", Input: json.RawMessage(tc.input)})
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
		staticSE   core.SideEffect
		classifySE core.SideEffect
		target     string
		wantSE     core.SideEffect
		wantRerun  bool
	}{
		{
			name:       "static_mutating_cannot_downgrade_to_readonly",
			toolName:   "bash",
			staticSE:   core.SideEffectMutating,
			classifySE: core.SideEffectReadOnly,
			target:     "ls",
			wantSE:     core.SideEffectMutating,
			wantRerun:  false,
		},
		{
			name:       "static_readonly_inherits_on_empty_classifier_side_effect",
			toolName:   "read",
			staticSE:   core.SideEffectReadOnly,
			classifySE: "",
			target:     "/workspace/a.go",
			wantSE:     core.SideEffectReadOnly,
			wantRerun:  true,
		},
		{
			name:       "static_mutating_inherits_on_empty_classifier_side_effect",
			toolName:   "memory_write",
			staticSE:   core.SideEffectMutating,
			classifySE: "",
			target:     "global/notes.md",
			wantSE:     core.SideEffectMutating,
			wantRerun:  false,
		},
		{
			name:       "static_unknown_stays_unknown_on_empty_classifier_side_effect",
			toolName:   "call_mcp_tool",
			staticSE:   core.SideEffectUnknown,
			classifySE: "",
			target:     "mcp:s/t",
			wantSE:     core.SideEffectUnknown,
			wantRerun:  false,
		},
		{
			name:       "static_readonly_can_escalate_to_mutating",
			toolName:   "read",
			staticSE:   core.SideEffectReadOnly,
			classifySE: core.SideEffectMutating,
			target:     "/workspace/a.go",
			wantSE:     core.SideEffectMutating,
			wantRerun:  false,
		},
		{
			name:       "invalid_static_fails_closed_even_if_classifier_claims_readonly",
			toolName:   "broken",
			staticSE:   core.SideEffect("bogus"),
			classifySE: core.SideEffectReadOnly,
			target:     "x",
			wantSE:     core.SideEffectUnknown,
			wantRerun:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clTool := &classifiedStubTool{
				stubTool: newStubTool(tc.toolName, tc.staticSE, ""),
				classifyFn: func(_ context.Context, _ core.Call) (core.CallMetadata, error) {
					return core.CallMetadata{ResolvedTarget: tc.target, SideEffect: tc.classifySE}, nil
				},
			}
			got, err := core.ResolveCallMetadata(ctx, clTool, core.Call{ToolName: tc.toolName})
			if err != nil {
				t.Fatalf("ResolveCallMetadata err = %v", err)
			}
			want := core.CallMetadata{ResolvedTarget: tc.target, SideEffect: tc.wantSE}
			if got != want {
				t.Fatalf("ResolveCallMetadata = %+v, want %+v", got, want)
			}
			if got.SideEffect.CanAutoRerun() != tc.wantRerun {
				t.Fatalf("CanAutoRerun() = %v, want %v", got.SideEffect.CanAutoRerun(), tc.wantRerun)
			}

			req := core.PolicyRequest{
				Definition:          core.Definition{Name: tc.toolName, SideEffect: tc.staticSE},
				EffectiveSideEffect: tc.classifySE,
			}
			if reqSE := req.ResolvedSideEffect(); reqSE != tc.wantSE {
				t.Fatalf("PolicyRequest.ResolvedSideEffect() = %q, want %q", reqSE, tc.wantSE)
			}
		})
	}
}

func TestResultResolvedWaitForTaskID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		res  core.Result
		want string
	}{
		{
			name: "direct_field_takes_precedence",
			res: core.Result{
				Output:        "waiting",
				WaitForTaskID: " tsk_direct ",
				Metadata:      map[string]string{core.MetadataKeyWaitForTaskID: "tsk_meta"},
			},
			want: "tsk_direct",
		},
		{
			name: "metadata_fallback",
			res: core.Result{
				Output:   "waiting",
				Metadata: map[string]string{core.MetadataKeyWaitForTaskID: " tsk_meta "},
			},
			want: "tsk_meta",
		},
		{
			name: "error_result_never_suspends",
			res: core.Result{
				Output:        "failed",
				IsError:       true,
				WaitForTaskID: "tsk_err",
				Metadata:      map[string]string{core.MetadataKeyWaitForTaskID: "tsk_err"},
			},
			want: "",
		},
		{
			name: "empty_when_absent",
			res:  core.Result{Output: "ok"},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.res.ResolvedWaitForTaskID(); got != tc.want {
				t.Fatalf("ResolvedWaitForTaskID() = %q, want %q", got, tc.want)
			}
		})
	}
}
