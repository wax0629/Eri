package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestRuntimeCapabilitiesAndOwnershipClose(t *testing.T) {
	t.Parallel()

	// Default capabilities marshal packs as [] (non-null JSON array) and always include "core".
	defaultRT := newTestRuntime(t)
	defaultCaps := defaultRT.Capabilities()
	rawDefault, err := json.Marshal(defaultCaps)
	if err != nil {
		t.Fatalf("json.Marshal(defaultCaps) error: %v", err)
	}
	if !strings.Contains(string(rawDefault), `"packs":[]`) || !reflect.DeepEqual(defaultCaps.Modules, []string{"core"}) {
		t.Fatalf("default capabilities JSON = %s, want modules=[core] and non-null packs=[]", string(rawDefault))
	}

	var closeOrder []string
	var orderMu sync.Mutex
	var closeCalls atomic.Int32
	closerErr := errors.New("boom closer")

	recordClose := func(name string, retErr error) func(context.Context) error {
		return func(context.Context) error {
			closeCalls.Add(1)
			orderMu.Lock()
			closeOrder = append(closeOrder, name)
			orderMu.Unlock()
			return retErr
		}
	}

	rt, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithCapability(core.CapabilityRegistration{
			Module: "telemetry",
			Pack:   "inspector-pack",
			Close:  recordClose("telemetry", closerErr),
		}),
		core.WithCapability(core.CapabilityRegistration{
			Module: "coding",
			Pack:   "coding-pack",
			Close:  recordClose("coding", nil),
		}),
		core.WithCapability(core.CapabilityRegistration{Module: "coding", Pack: "coding-pack"}),
		core.WithCapability(core.CapabilityRegistration{Module: "core"}),
		core.WithCapability(core.CapabilityRegistration{Pack: "theme-pack", Close: recordClose("theme-pack", nil)}),
		core.WithCapability(core.CapabilityRegistration{Close: recordClose("anon", nil)}),
	)
	if err != nil {
		t.Fatalf("core.New() error: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	caps := rt.Capabilities()
	wantMods := []string{"coding", "core", "telemetry"}
	wantPacks := []string{"coding-pack", "inspector-pack", "theme-pack"}
	if !reflect.DeepEqual(caps.Modules, wantMods) || !reflect.DeepEqual(caps.Packs, wantPacks) {
		t.Fatalf("Capabilities() = %+v, want modules=%v packs=%v", caps, wantMods, wantPacks)
	}
	testkit.AssertJSONRoundtrip(t, caps)

	// Mutating returned slices must not mutate Runtime internal state.
	caps.Modules[0] = "tampered"
	caps.Packs[0] = "tampered"
	if again := rt.Capabilities(); !reflect.DeepEqual(again.Modules, wantMods) || !reflect.DeepEqual(again.Packs, wantPacks) {
		t.Fatalf("Capabilities() mutated after caller edit: %+v", again)
	}

	// Concurrent Close/Shutdown invocations are race-free and run each closer exactly once.
	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if idx%2 == 0 {
				errs[idx] = rt.Close()
			} else {
				errs[idx] = rt.Shutdown(context.Background())
			}
		}(i)
	}
	close(start)
	wg.Wait()

	matchedErr := 0
	for _, err := range errs {
		if errors.Is(err, closerErr) {
			matchedErr++
		} else if err != nil {
			t.Fatalf("unexpected close error: %v", err)
		}
	}
	if matchedErr != 1 {
		t.Fatalf("close callers observing closerErr = %d, want 1", matchedErr)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("second Close() = %v, want nil", err)
	}
	if closeCalls.Load() != 4 {
		t.Fatalf("total capability closer calls = %d, want 4", closeCalls.Load())
	}
	if wantOrder := []string{"telemetry", "coding", "theme-pack", "anon"}; !reflect.DeepEqual(closeOrder, wantOrder) {
		t.Fatalf("closer order = %v, want %v", closeOrder, wantOrder)
	}

	// Owned EventBus and Store must be closed even though the first closer returned an error.
	if _, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); !errors.Is(err, core.ErrEventBusClosed) {
		t.Fatalf("owned EventBus.Publish after Close = %v, want %v", err, core.ErrEventBusClosed)
	}
	if _, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "Closed"}); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("owned Store.CreateSession after Close = %v, want %v", err, store.ErrClosed)
	}

	// Externally injected Store, EventBus, Models, and Auth must NOT be closed by Runtime.Close.
	extDir := t.TempDir()
	extStore, err := store.Open(filepath.Join(extDir, "ext.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = extStore.Close() })
	extModels, err := model.OpenModelRegistry(filepath.Join(extDir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	extAuth, err := model.OpenAuthStore(filepath.Join(extDir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	extBus := core.NewEventBus()
	t.Cleanup(func() { _ = extBus.Close() })

	extRT, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithStore(extStore),
		core.WithModelRegistry(extModels),
		core.WithAuthStore(extAuth),
		core.WithEventBus(extBus),
	)
	if err != nil {
		t.Fatalf("core.New(external deps) error: %v", err)
	}
	t.Cleanup(func() { _ = extRT.Close() })

	if extRT.Models() != extModels || extRT.Auth() != extAuth {
		t.Fatalf("injected Models/Auth pointers were not preserved")
	}
	if err := extRT.Close(); err != nil {
		t.Fatalf("extRT.Close() error: %v", err)
	}
	if _, err := extStore.CreateSession(context.Background(), store.Session{Title: "AliveAfterClose"}); err != nil {
		t.Fatalf("external store closed by Runtime.Close: %v", err)
	}
	if _, err := extBus.Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "s1"}); err != nil {
		t.Fatalf("external event bus closed by Runtime.Close: %v", err)
	}
}

func TestLoopDecisionsAndJSONRoundtrip(t *testing.T) {
	t.Parallel()

	decisions := []struct {
		got        core.LoopDecision
		want       core.LoopDecisionKind
		wantSource string
	}{
		{got: core.ProceedDecision(), want: core.LoopDecisionProceed},
		{got: core.ContinueWithPromptDecision("try another approach"), want: core.LoopDecisionContinueWithPrompt},
		{
			got:        core.ContinueWithPromptDecision("verify gaps").WithSource("  " + core.MessageSourceCompletionCheck + "  "),
			want:       core.LoopDecisionContinueWithPrompt,
			wantSource: core.MessageSourceCompletionCheck,
		},
		{got: core.HaltDecision("repeated doom loop"), want: core.LoopDecisionHalt},
	}
	for _, tc := range decisions {
		if tc.got.Kind != tc.want || !tc.got.Kind.IsValid() || tc.got.Source != tc.wantSource {
			t.Fatalf("decision %+v: want valid kind=%q source=%q", tc.got, tc.want, tc.wantSource)
		}
		testkit.AssertJSONRoundtrip(t, tc.got)
	}
	if core.LoopDecisionKind("").IsValid() || core.LoopDecisionKind("unknown").IsValid() {
		t.Fatalf("invalid LoopDecisionKind unexpectedly reported valid")
	}
}

func TestSyntheticMessageMetadataHelpers(t *testing.T) {
	t.Parallel()

	t.Run("build_and_parse_canonical_sources", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			input      string
			wantSource string
		}{
			{input: core.MessageSourceCompletionCheck, wantSource: "completion_check"},
			{input: "  completion_check  ", wantSource: "completion_check"},
			{input: core.MessageSourceLoopHook, wantSource: "loop_hook"},
			{input: core.MessageSourceLengthContinue, wantSource: "length_continue"},
			{input: "", wantSource: "loop_hook"},
			{input: "   ", wantSource: "loop_hook"},
			{input: " custom_hook ", wantSource: "loop_hook"},
			{input: "user", wantSource: "loop_hook"},
		}
		for _, tc := range cases {
			raw := core.SyntheticMessageMetadata(tc.input)
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal SyntheticMessageMetadata(%q): %v", tc.input, err)
			}
			if syn, ok := decoded["synthetic"].(bool); !ok || !syn {
				t.Fatalf("SyntheticMessageMetadata(%q) = %s: synthetic=%v, want true", tc.input, string(raw), decoded["synthetic"])
			}
			if src, ok := decoded["source"].(string); !ok || src != tc.wantSource {
				t.Fatalf("SyntheticMessageMetadata(%q) = %s: source=%v, want %q", tc.input, string(raw), decoded["source"], tc.wantSource)
			}
			if !core.IsSyntheticMessage(raw) || core.MessageSource(raw) != tc.wantSource {
				t.Fatalf("helpers mismatch for %s: synthetic=%v source=%q", string(raw), core.IsSyntheticMessage(raw), core.MessageSource(raw))
			}
		}
	})

	t.Run("defensive_parse_for_non_synthetic_and_malformed_metadata", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name       string
			raw        json.RawMessage
			wantSynth  bool
			wantSource string
		}{
			{name: "nil", raw: nil},
			{name: "empty_object", raw: json.RawMessage(`{}`)},
			{name: "null_literal", raw: json.RawMessage(`null`)},
			{name: "invalid_json", raw: json.RawMessage(`{broken`)},
			{name: "non_object_array", raw: json.RawMessage(`[]`)},
			{name: "synthetic_false", raw: json.RawMessage(`{"synthetic":false,"source":"web"}`), wantSource: "web"},
			{name: "synthetic_string_ignored", raw: json.RawMessage(`{"synthetic":"true","source":"completion_check"}`), wantSource: "completion_check"},
			{name: "source_number_ignored", raw: json.RawMessage(`{"synthetic":true,"source":42}`), wantSynth: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := core.IsSyntheticMessage(tc.raw); got != tc.wantSynth {
					t.Fatalf("IsSyntheticMessage(%s) = %v, want %v", string(tc.raw), got, tc.wantSynth)
				}
				if got := core.MessageSource(tc.raw); got != tc.wantSource {
					t.Fatalf("MessageSource(%s) = %q, want %q", string(tc.raw), got, tc.wantSource)
				}
			})
		}
	})
}

func TestContextExhaustedErrorFormatting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  *core.ContextExhaustedError
		want string
	}{
		{
			name: "exceeds_hard_limit",
			err:  &core.ContextExhaustedError{Reason: "compacted context still exceeds hard model input limit", EstimatedTokens: 280000, HardLimitTokens: 272000, Suggestion: "use /handoff"},
			want: "context_exhausted: compacted context still exceeds hard model input limit; estimated=280000 tokens > limit=272000 tokens; use /handoff",
		},
		{
			name: "equals_hard_limit",
			err:  &core.ContextExhaustedError{Reason: "compaction failed 2 consecutive times", EstimatedTokens: 7488, HardLimitTokens: 7488},
			want: "context_exhausted: compaction failed 2 consecutive times; estimated=7488 tokens, limit=7488 tokens",
		},
		{
			name: "below_hard_limit_consecutive_failure",
			err:  &core.ContextExhaustedError{Reason: "compaction failed 2 consecutive times (no net savings)", EstimatedTokens: 6667, HardLimitTokens: 7488, Suggestion: "use /handoff"},
			want: "context_exhausted: compaction failed 2 consecutive times (no net savings); estimated=6667 tokens, limit=7488 tokens; use /handoff",
		},
		{
			name: "estimated_only",
			err:  &core.ContextExhaustedError{Reason: "window exhausted", EstimatedTokens: 9000},
			want: "context_exhausted: window exhausted; estimated=9000 tokens",
		},
		{
			name: "empty_fields",
			err:  &core.ContextExhaustedError{Reason: "  ", HardLimitTokens: 7488, Suggestion: "\t"},
			want: "context_exhausted",
		},
		{name: "nil_receiver", err: nil, want: "context_exhausted"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.err.Error()
			if got != tc.want {
				t.Fatalf("Error() = %q, want %q", got, tc.want)
			}
			if !core.IsContextExhaustedMessage(got) || !errors.Is(tc.err, core.ErrContextExhausted) {
				t.Fatalf("Error() %q failed sentinel/prefix check", got)
			}
		})
	}
}
