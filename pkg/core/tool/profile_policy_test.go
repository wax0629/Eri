package tool_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/tool"
)

func TestToolProfileFilteringAndConservativeUnknownHandling(t *testing.T) {
	t.Parallel()

	for _, p := range []tool.ToolProfile{tool.ToolProfileFull, tool.ToolProfileDream, tool.ToolProfileReadOnly} {
		if !p.IsValid() {
			t.Errorf("%q.IsValid() = false, want true", p)
		}
	}
	for _, p := range []tool.ToolProfile{"", "admin", "READONLY"} {
		if p.IsValid() {
			t.Errorf("%q.IsValid() = true, want false", p)
		}
		if p.Allows(tool.Definition{Name: "read", SideEffect: tool.SideEffectReadOnly}) {
			t.Errorf("invalid profile %q allowed read tool", p)
		}
	}

	reg := tool.NewRegistry()
	registerStandardToolset(t, reg)

	cases := []struct {
		name      string
		profile   tool.ToolProfile
		opts      []tool.FilterOption
		wantNames []string
		wantErr   error
	}{
		{
			name:    "invalid_profile_errors",
			profile: tool.ToolProfile("unknown"),
			wantErr: tool.ErrInvalidProfile,
		},
		{
			name:      "full_exposes_all_sorted",
			profile:   tool.ToolProfileFull,
			wantNames: []string{"bash", "call_mcp_tool", "grep", "load_skill", "memory_read", "memory_remote", "memory_write", "read", "read_blob", "spawn_subtask", "write"},
		},
		{
			name:      "dream_allows_readonly_and_memory_tools_only",
			profile:   tool.ToolProfileDream,
			wantNames: []string{"grep", "load_skill", "memory_read", "memory_write", "read", "read_blob"},
		},
		{
			name:      "readonly_blocks_mutating_and_unknown_side_effects",
			profile:   tool.ToolProfileReadOnly,
			wantNames: []string{"grep", "load_skill", "memory_read", "read", "read_blob"},
		},
		{
			name:    "readonly_with_allowlisted_mcp_cannot_bypass_mutating_tools",
			profile: tool.ToolProfileReadOnly,
			opts: []tool.FilterOption{
				tool.WithAllowReadOnlyUnknown("call_mcp_tool", "bash"),
				tool.WithAllowTools("read", "call_mcp_tool", "bash", "memory_write"),
			},
			wantNames: []string{"call_mcp_tool", "read"},
		},
		{
			name:    "full_with_deny_and_chained_predicates",
			profile: tool.ToolProfileFull,
			opts: []tool.FilterOption{
				tool.WithDenyTools("bash", "spawn_subtask"),
				tool.WithFilterPredicate(func(d tool.Definition) bool { return d.Name != "write" }),
				tool.WithFilterPredicate(func(d tool.Definition) bool { return d.SideEffect != tool.SideEffectUnknown }),
			},
			wantNames: []string{"grep", "load_skill", "memory_read", "memory_write", "read", "read_blob"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			defs, err := reg.Filter(tc.profile, tc.opts...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Filter err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if _, mErr := reg.FilterModelDefinitions(tc.profile, tc.opts...); !errors.Is(mErr, tc.wantErr) {
					t.Fatalf("FilterModelDefinitions err = %v, want %v", mErr, tc.wantErr)
				}
				return
			}
			if got := defNames(defs); !slices.Equal(got, tc.wantNames) {
				t.Fatalf("Filter names = %v, want %v", got, tc.wantNames)
			}
			mdefs, err := reg.FilterModelDefinitions(tc.profile, tc.opts...)
			if err != nil {
				t.Fatalf("FilterModelDefinitions err = %v", err)
			}
			if len(mdefs) != len(tc.wantNames) {
				t.Fatalf("len(FilterModelDefinitions) = %d, want %d", len(mdefs), len(tc.wantNames))
			}
			if got := modelDefNames(mdefs); !slices.Equal(got, tc.wantNames) {
				t.Fatalf("FilterModelDefinitions names = %v, want %v", got, tc.wantNames)
			}
		})
	}

	// Mutating caller slices after constructing FilterOptions must not alter option behavior.
	allowBuf := []string{"read", "call_mcp_tool"}
	denyBuf := []string{"grep"}
	unknownBuf := []string{"call_mcp_tool"}
	allowOpt := tool.WithAllowTools(allowBuf...)
	denyOpt := tool.WithDenyTools(denyBuf...)
	unknownOpt := tool.WithAllowReadOnlyUnknown(unknownBuf...)
	allowBuf[0], denyBuf[0], unknownBuf[0] = "bash", "read", "bash"

	defs, err := reg.Filter(tool.ToolProfileReadOnly, allowOpt, denyOpt, unknownOpt)
	if err != nil {
		t.Fatalf("Filter with reused options err = %v", err)
	}
	if got := defNames(defs); !slices.Equal(got, []string{"call_mcp_tool", "read"}) {
		t.Fatalf("Filter with mutated caller slices = %v, want [call_mcp_tool read]", got)
	}

	// Unvalidated direct Definition with invalid SideEffect is conservatively rejected by all profiles.
	invalidDef := tool.Definition{Name: "memory_corrupt", SideEffect: tool.SideEffect("custom_unknown")}
	for _, p := range []tool.ToolProfile{tool.ToolProfileFull, tool.ToolProfileDream, tool.ToolProfileReadOnly} {
		if p.Allows(invalidDef) {
			t.Fatalf("profile %q allowed invalid SideEffect definition", p)
		}
	}
}

func TestPolicyChainShortCircuitAndFailClosed(t *testing.T) {
	t.Parallel()

	sampleReq := tool.PolicyRequest{
		Call:                tool.Call{ToolUseID: "u1", ToolName: "bash", Input: json.RawMessage(`{"cmd":"ls"}`)},
		Definition:          tool.Definition{Name: "bash", Parameters: json.RawMessage(`{"type":"object"}`), SideEffect: tool.SideEffectMutating},
		Profile:             tool.ToolProfileFull,
		ResolvedTarget:      "bash",
		EffectiveSideEffect: tool.SideEffectMutating,
	}

	testkit.AssertJSONRoundtrip(t, tool.PolicyDecision{
		Verdict:  tool.PolicyDeny,
		Reason:   "restricted",
		Hook:     "safe-mode",
		Metadata: map[string]string{"rule": "no_shell"},
	})

	if reqNoEff := (tool.PolicyRequest{Definition: tool.Definition{SideEffect: tool.SideEffect("bogus")}}); reqNoEff.ResolvedSideEffect() != tool.SideEffectUnknown {
		t.Fatalf("ResolvedSideEffect(bogus) = %q, want unknown", reqNoEff.ResolvedSideEffect())
	}
	if got := sampleReq.ResolvedSideEffect(); got != tool.SideEffectMutating {
		t.Fatalf("ResolvedSideEffect() = %q, want mutating", got)
	}

	t.Run("empty_and_nil_hooks_allow", func(t *testing.T) {
		t.Parallel()
		var typedNilHook tool.PolicyHookFunc
		var nilChanHook chanToolAndHook
		chain := tool.NewPolicyChain(nil, typedNilHook, nilChanHook)
		if chain.Len() != 0 {
			t.Fatalf("Len() = %d, want 0", chain.Len())
		}
		dec, err := chain.Evaluate(context.Background(), sampleReq)
		if err != nil || !dec.IsAllowed() || dec.IsDenied() {
			t.Fatalf("Evaluate empty chain = (%+v, %v), want allow", dec, err)
		}
		if withChan := chain.Append(make(chanToolAndHook)); withChan.Len() != 1 {
			t.Fatalf("Append(non-nil chan).Len() = %d, want 1", withChan.Len())
		}
	})

	t.Run("deny_short_circuits_and_preserves_reason", func(t *testing.T) {
		t.Parallel()
		var secondCalled atomic.Bool
		var secondSawMutated atomic.Bool
		chain := tool.NewPolicyChain(
			tool.PolicyHookFunc(func(_ context.Context, req tool.PolicyRequest) (tool.PolicyDecision, error) {
				req.Call.Input[0] = 'X' // Must not leak into subsequent hooks or caller.
				req.Definition.Parameters[0] = 'Y'
				return tool.PolicyDecision{Verdict: tool.PolicyAllow, Hook: "audit", Reason: "ok", Metadata: map[string]string{"step": "1"}}, nil
			}),
			tool.PolicyHookFunc(func(_ context.Context, req tool.PolicyRequest) (tool.PolicyDecision, error) {
				if !bytes.Equal(req.Call.Input, []byte(`{"cmd":"ls"}`)) || !bytes.Equal(req.Definition.Parameters, []byte(`{"type":"object"}`)) {
					secondSawMutated.Store(true)
				}
				return tool.PolicyDecision{Verdict: tool.PolicyDeny, Hook: "guard"}, nil
			}),
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				secondCalled.Store(true)
				return tool.AllowDecision(), nil
			}),
		)
		dec, err := chain.Evaluate(context.Background(), sampleReq)
		if err != nil {
			t.Fatalf("Evaluate err = %v", err)
		}
		if !dec.IsDenied() || dec.IsAllowed() || dec.Reason == "" || dec.Hook != "guard" {
			t.Fatalf("Evaluate decision = %+v, want deny from guard with default reason", dec)
		}
		if secondCalled.Load() {
			t.Fatal("hook after deny was executed, expected short-circuit")
		}
		if secondSawMutated.Load() {
			t.Fatal("subsequent hook received request mutated by earlier hook")
		}
		if sampleReq.Call.Input[0] != '{' || sampleReq.Definition.Parameters[0] != '{' {
			t.Fatal("hook mutated caller PolicyRequest")
		}
	})

	t.Run("invalid_verdict_fails_closed_and_short_circuits", func(t *testing.T) {
		t.Parallel()
		var afterInvalid atomic.Bool
		chain := tool.NewPolicyChain(
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				return tool.PolicyDecision{}, nil // zero-value verdict must fail closed
			}),
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				afterInvalid.Store(true)
				return tool.AllowDecision(), nil
			}),
		)
		dec, err := chain.Evaluate(context.Background(), sampleReq)
		if !errors.Is(err, tool.ErrInvalidPolicy) || dec.IsAllowed() {
			t.Fatalf("Evaluate zero verdict = (%+v, %v), want ErrInvalidPolicy", dec, err)
		}
		if afterInvalid.Load() {
			t.Fatal("hook after invalid verdict ran, expected short-circuit")
		}
	})

	t.Run("error_and_cancellation_short_circuit", func(t *testing.T) {
		t.Parallel()
		hookErr := errors.New("policy backend unavailable")
		base := tool.NewPolicyChain(
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				return tool.AllowDecision(), nil
			}),
		)
		errChain := base.Append(
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				return tool.PolicyDecision{}, hookErr
			}),
		)
		if base.Len() != 1 || errChain.Len() != 2 {
			t.Fatalf("Append mutated base chain: base=%d extended=%d", base.Len(), errChain.Len())
		}
		if _, err := errChain.Evaluate(context.Background(), sampleReq); !errors.Is(err, hookErr) {
			t.Fatalf("err = %v, want %v", err, hookErr)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := base.Evaluate(canceledCtx, sampleReq); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v, want context.Canceled", err)
		}

		// Cancellation occurring inside the final hook must still short-circuit an Allow decision.
		lateCtx, lateCancel := context.WithCancel(context.Background())
		lateCancelChain := tool.NewPolicyChain(
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				lateCancel()
				return tool.AllowDecision(), nil
			}),
		)
		if dec, err := lateCancelChain.Evaluate(lateCtx, sampleReq); !errors.Is(err, context.Canceled) || dec.IsAllowed() {
			t.Fatalf("last-hook cancel Evaluate = (%+v, %v), want (non-allow, context.Canceled)", dec, err)
		}
	})

	t.Run("allow_aggregation_and_decision_clone_isolation", func(t *testing.T) {
		t.Parallel()
		h1Meta := map[string]string{"a": "1", "b": "1"}
		h2Meta := map[string]string{"b": "2", "c": "3"}
		allowChain := tool.NewPolicyChain(
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				return tool.PolicyDecision{Verdict: tool.PolicyAllow, Hook: "h1", Reason: "r1", Metadata: h1Meta}, nil
			}),
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				return tool.PolicyDecision{Verdict: tool.PolicyAllow, Hook: "h2", Metadata: h2Meta}, nil
			}),
		)
		dec, err := allowChain.Evaluate(context.Background(), sampleReq)
		if err != nil {
			t.Fatalf("allowChain.Evaluate err = %v", err)
		}
		wantAllowMeta := map[string]string{"a": "1", "b": "2", "c": "3"}
		if !dec.IsAllowed() || dec.Hook != "h2" || dec.Reason != "r1" || !maps.Equal(dec.Metadata, wantAllowMeta) {
			t.Fatalf("allowChain decision = %+v, want (allow, hook=h2, reason=r1, meta=%v)", dec, wantAllowMeta)
		}
		dec.Metadata["a"] = "mutated"
		dec.Metadata["c"] = "mutated"
		if h1Meta["a"] != "1" || h2Meta["c"] != "3" {
			t.Fatalf("mutating allow decision polluted hook metadata: h1=%v h2=%v", h1Meta, h2Meta)
		}
		if dec2, err := allowChain.Evaluate(context.Background(), sampleReq); err != nil || !maps.Equal(dec2.Metadata, wantAllowMeta) {
			t.Fatalf("second allowChain.Evaluate = (%+v, %v), want meta=%v", dec2, err, wantAllowMeta)
		}

		denyMeta := map[string]string{"rule": "r1"}
		denyChain := tool.NewPolicyChain(
			tool.PolicyHookFunc(func(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
				return tool.PolicyDecision{Verdict: tool.PolicyDeny, Hook: "deny-h", Reason: "blocked", Metadata: denyMeta}, nil
			}),
		)
		denyDec, err := denyChain.Evaluate(context.Background(), sampleReq)
		if err != nil {
			t.Fatalf("denyChain.Evaluate err = %v", err)
		}
		if !denyDec.IsDenied() || denyDec.Hook != "deny-h" || denyDec.Reason != "blocked" || !maps.Equal(denyDec.Metadata, map[string]string{"rule": "r1"}) {
			t.Fatalf("denyChain decision = %+v", denyDec)
		}
		denyDec.Metadata["rule"] = "tampered"
		if denyMeta["rule"] != "r1" {
			t.Fatalf("mutating deny decision polluted hook metadata: %v", denyMeta)
		}
		if denyDec2, err := denyChain.Evaluate(context.Background(), sampleReq); err != nil || denyDec2.Metadata["rule"] != "r1" {
			t.Fatalf("second denyChain.Evaluate = (%+v, %v), want rule=r1", denyDec2, err)
		}

		cloned := denyDec.Clone()
		cloned.Metadata["rule"] = "cloned"
		if denyDec.Metadata["rule"] != "tampered" {
			t.Fatalf("PolicyDecision.Clone shared Metadata map: %v", denyDec.Metadata)
		}
	})
}

func TestProfilePolicyHook_PerCallEnforcement(t *testing.T) {
	t.Parallel()

	reg := tool.NewRegistry()
	registerStandardToolset(t, reg)
	mustDef := func(name string) tool.Definition {
		t.Helper()
		def, ok := reg.Definition(name)
		if !ok {
			t.Fatalf("missing tool %q in standardToolset", name)
		}
		return def
	}

	standardHook := tool.NewProfilePolicyHook(
		tool.WithAllowReadOnlyUnknown("call_mcp_tool"),
		tool.WithDenyTools("grep"),
	)
	dreamRemoteHook := tool.NewProfilePolicyHook(
		tool.WithAllowReadOnlyUnknown("call_mcp_tool", "memory_remote"),
	)

	cases := []struct {
		name      string
		hook      tool.PolicyHook
		profile   tool.ToolProfile
		toolName  string
		effective tool.SideEffect
		wantAllow bool
	}{
		{"readonly_allowlisted_mcp_resolved_readonly", standardHook, tool.ToolProfileReadOnly, "call_mcp_tool", tool.SideEffectReadOnly, true},
		{"readonly_allowlisted_mcp_resolved_mutating", standardHook, tool.ToolProfileReadOnly, "call_mcp_tool", tool.SideEffectMutating, false},
		{"readonly_allowlisted_mcp_resolved_unknown", standardHook, tool.ToolProfileReadOnly, "call_mcp_tool", tool.SideEffectUnknown, false},
		{"readonly_allowlisted_mcp_resolved_empty", standardHook, tool.ToolProfileReadOnly, "call_mcp_tool", "", false},
		{"readonly_blocks_hallucinated_bash_even_with_readonly_override", standardHook, tool.ToolProfileReadOnly, "bash", tool.SideEffectReadOnly, false},
		{"readonly_blocks_denied_grep", standardHook, tool.ToolProfileReadOnly, "grep", tool.SideEffectReadOnly, false},
		{"readonly_allows_read", standardHook, tool.ToolProfileReadOnly, "read", "", true},
		{"readonly_blocks_read_escalated_to_mutating", standardHook, tool.ToolProfileReadOnly, "read", tool.SideEffectMutating, false},
		{"dream_allows_memory_write", standardHook, tool.ToolProfileDream, "memory_write", "", true},
		{"dream_blocks_memory_write_escalated_to_unknown", standardHook, tool.ToolProfileDream, "memory_write", tool.SideEffectUnknown, false},
		{"dream_blocks_unknown_memory_remote_mutating_default", standardHook, tool.ToolProfileDream, "memory_remote", tool.SideEffectMutating, false},
		{"dream_blocks_allowlisted_unknown_memory_remote_mutating", dreamRemoteHook, tool.ToolProfileDream, "memory_remote", tool.SideEffectMutating, false},
		{"dream_allows_allowlisted_unknown_memory_remote_readonly", dreamRemoteHook, tool.ToolProfileDream, "memory_remote", tool.SideEffectReadOnly, true},
		{"dream_allows_allowlisted_mcp_readonly", standardHook, tool.ToolProfileDream, "call_mcp_tool", tool.SideEffectReadOnly, true},
		{"full_allows_bash", standardHook, tool.ToolProfileFull, "bash", tool.SideEffectMutating, true},
		{"full_respects_deny_option", standardHook, tool.ToolProfileFull, "grep", tool.SideEffectReadOnly, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			def := mustDef(tc.toolName)
			req := tool.PolicyRequest{
				Call:                tool.Call{ToolUseID: "u1", ToolName: tc.toolName},
				Definition:          def,
				Profile:             tc.profile,
				EffectiveSideEffect: tc.effective,
			}
			dec, err := tc.hook.Evaluate(context.Background(), req)
			if err != nil {
				t.Fatalf("Evaluate err = %v", err)
			}
			if dec.IsAllowed() != tc.wantAllow {
				t.Fatalf("Evaluate(%s, %s, eff=%q) = %+v, wantAllow=%v", tc.profile, tc.toolName, tc.effective, dec, tc.wantAllow)
			}
			if !tc.wantAllow && dec.Reason == "" {
				t.Fatalf("deny decision missing Reason: %+v", dec)
			}
		})
	}

	// Contract errors fail closed rather than silently allowing or misclassifying.
	readDef := mustDef("read")
	if _, err := standardHook.Evaluate(context.Background(), tool.PolicyRequest{
		Call:       tool.Call{ToolName: "read"},
		Definition: readDef,
		Profile:    tool.ToolProfile("invalid"),
	}); !errors.Is(err, tool.ErrInvalidProfile) {
		t.Fatalf("invalid profile err = %v, want ErrInvalidProfile", err)
	}
	if _, err := standardHook.Evaluate(context.Background(), tool.PolicyRequest{
		Call:       tool.Call{ToolName: "bash"},
		Definition: readDef,
		Profile:    tool.ToolProfileReadOnly,
	}); !errors.Is(err, tool.ErrInvalidTool) {
		t.Fatalf("mismatched tool name err = %v, want ErrInvalidTool", err)
	}
	if _, err := standardHook.Evaluate(context.Background(), tool.PolicyRequest{
		Call:       tool.Call{ToolName: ""},
		Definition: tool.Definition{SideEffect: tool.SideEffectReadOnly},
		Profile:    tool.ToolProfileReadOnly,
	}); !errors.Is(err, tool.ErrInvalidTool) {
		t.Fatalf("empty tool name err = %v, want ErrInvalidTool", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := standardHook.Evaluate(canceledCtx, tool.PolicyRequest{
		Call:       tool.Call{ToolName: "read"},
		Definition: readDef,
		Profile:    tool.ToolProfileReadOnly,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
}

func TestPolicyChainConcurrency(t *testing.T) {
	t.Parallel()

	chain := tool.NewPolicyChain(
		tool.NewProfilePolicyHook(tool.WithAllowReadOnlyUnknown("call_mcp_tool")),
		tool.PolicyHookFunc(func(_ context.Context, req tool.PolicyRequest) (tool.PolicyDecision, error) {
			if req.Call.ToolName == "bash" && req.ResolvedTarget == "rm -rf /" {
				return tool.DenyDecision("dangerous command"), nil
			}
			return tool.AllowDecision(), nil
		}),
	)

	const workers = 16
	const iters = 30
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				req := tool.PolicyRequest{
					Call: tool.Call{ToolUseID: "u", ToolName: "read", Input: json.RawMessage(`{"path":"a.go"}`)},
					Definition: tool.Definition{
						Name:       "read",
						Parameters: json.RawMessage(`{"type":"object"}`),
						SideEffect: tool.SideEffectReadOnly,
					},
					Profile: tool.ToolProfileReadOnly,
				}
				wantDeny := (id+i)%3 == 0
				if wantDeny {
					req.Call.ToolName = "call_mcp_tool"
					req.Definition.Name = "call_mcp_tool"
					req.Definition.SideEffect = tool.SideEffectUnknown
				}
				dec, err := chain.Evaluate(context.Background(), req)
				if err != nil {
					errs <- err
					return
				}
				if dec.IsDenied() != wantDeny {
					errs <- errors.New("unexpected policy verdict")
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent PolicyChain.Evaluate error: %v", err)
	}
}
