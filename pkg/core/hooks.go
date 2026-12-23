package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	coreCapabilityModule = "core"

	// ErrorCodeContextExhausted is the machine-readable error code prefixed onto
	// Run.ErrorMessage and RunEventData.ErrorCode when context compaction trips the
	// no-gain or hard-limit circuit breaker.
	ErrorCodeContextExhausted = "context_exhausted"

	// MessageMetadataKeySynthetic is the boolean metadata key marking system-synthesized messages.
	MessageMetadataKeySynthetic = "synthetic"
	// MessageMetadataKeySource is the string metadata key identifying the internal origin of a message.
	MessageMetadataKeySource = "source"

	// MessageSourceCompletionCheck marks a synthetic user prompt injected by CompletionChecker.
	MessageSourceCompletionCheck = "completion_check"
	// MessageSourceLoopHook marks a synthetic user prompt injected by a generic BeforeRunEnd LoopHook.
	MessageSourceLoopHook = "loop_hook"
	// MessageSourceLengthContinue marks a synthetic user prompt injected after StopReasonLength text truncation.
	MessageSourceLengthContinue = "length_continue"
)

type syntheticMessageMeta struct {
	Synthetic bool   `json:"synthetic"`
	Source    string `json:"source"`
}

// SyntheticMessageMetadata builds canonical JSON metadata marking a system-synthesized message.
// Only frozen internal sources (completion_check, loop_hook, length_continue) are preserved;
// empty or unrecognized values fall back to MessageSourceLoopHook.
func SyntheticMessageMetadata(source string) json.RawMessage {
	raw, err := json.Marshal(syntheticMessageMeta{
		Synthetic: true,
		Source:    normalizeSyntheticSource(source),
	})
	if err != nil {
		return json.RawMessage(`{"synthetic":true,"source":"loop_hook"}`)
	}
	return raw
}

func normalizeSyntheticSource(source string) string {
	switch strings.TrimSpace(source) {
	case MessageSourceCompletionCheck:
		return MessageSourceCompletionCheck
	case MessageSourceLengthContinue:
		return MessageSourceLengthContinue
	default:
		return MessageSourceLoopHook
	}
}

// IsSyntheticMessage reports whether metadata marks a system-synthesized message (synthetic == true).
func IsSyntheticMessage(metadata json.RawMessage) bool {
	trimmed := bytes.TrimSpace(metadata)
	if len(trimmed) == 0 {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return false
	}
	syn, _ := obj[MessageMetadataKeySynthetic].(bool)
	return syn
}

// MessageSource returns the string value of the metadata "source" field, or "" when absent or non-string.
func MessageSource(metadata json.RawMessage) string {
	trimmed := bytes.TrimSpace(metadata)
	if len(trimmed) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return ""
	}
	src, _ := obj[MessageMetadataKeySource].(string)
	return src
}

// ErrContextExhausted is the structured sentinel error returned by a ContextHook when
// two-level compaction cannot reclaim enough context budget or the assembled prompt
// still exceeds the hard model window limit.
var ErrContextExhausted = errors.New(ErrorCodeContextExhausted)

// ContextExhaustedError carries structured diagnostics when a ContextHook trips the
// context-exhaustion circuit breaker. It unwraps to ErrContextExhausted.
type ContextExhaustedError struct {
	Reason          string `json:"reason,omitempty"`
	EstimatedTokens int64  `json:"estimated_tokens,omitempty"`
	HardLimitTokens int64  `json:"hard_limit_tokens,omitempty"`
	Suggestion      string `json:"suggestion,omitempty"`
}

// Error formats a clear error message prefixed with ErrorCodeContextExhausted.
func (e *ContextExhaustedError) Error() string {
	if e == nil {
		return ErrorCodeContextExhausted
	}
	var parts []string
	if r := strings.TrimSpace(e.Reason); r != "" {
		parts = append(parts, r)
	}
	switch {
	case e.EstimatedTokens > 0 && e.HardLimitTokens > 0 && e.EstimatedTokens > e.HardLimitTokens:
		parts = append(parts, fmt.Sprintf("estimated=%d tokens > limit=%d tokens", e.EstimatedTokens, e.HardLimitTokens))
	case e.EstimatedTokens > 0 && e.HardLimitTokens > 0:
		parts = append(parts, fmt.Sprintf("estimated=%d tokens, limit=%d tokens", e.EstimatedTokens, e.HardLimitTokens))
	case e.EstimatedTokens > 0:
		parts = append(parts, fmt.Sprintf("estimated=%d tokens", e.EstimatedTokens))
	}
	if s := strings.TrimSpace(e.Suggestion); s != "" {
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return ErrorCodeContextExhausted
	}
	return ErrorCodeContextExhausted + ": " + strings.Join(parts, "; ")
}

// Unwrap allows errors.Is(err, ErrContextExhausted) to match ContextExhaustedError.
func (e *ContextExhaustedError) Unwrap() error { return ErrContextExhausted }

// IsContextExhaustedMessage reports whether a persisted Run.ErrorMessage represents
// a context_exhausted terminal circuit break.
func IsContextExhaustedMessage(errMsg string) bool {
	trimmed := strings.TrimSpace(errMsg)
	return trimmed == ErrorCodeContextExhausted ||
		strings.HasPrefix(trimmed, ErrorCodeContextExhausted+":") ||
		strings.HasPrefix(trimmed, ErrorCodeContextExhausted+" ")
}

// LoopDecisionKind classifies how a LoopHook directs the core main loop.
type LoopDecisionKind string

const (
	// LoopDecisionProceed allows the main loop to continue normally.
	LoopDecisionProceed LoopDecisionKind = "proceed"
	// LoopDecisionContinueWithPrompt injects Prompt as soft feedback or follow-up input and continues.
	LoopDecisionContinueWithPrompt LoopDecisionKind = "continue_with_prompt"
	// LoopDecisionHalt trips the circuit breaker and terminates the Run as failed.
	LoopDecisionHalt LoopDecisionKind = "halt"
)

// IsValid reports whether k is a supported LoopDecisionKind.
func (k LoopDecisionKind) IsValid() bool {
	return k == LoopDecisionProceed || k == LoopDecisionContinueWithPrompt || k == LoopDecisionHalt
}

// LoopDecision is the action directive returned by LoopHook callbacks.
type LoopDecision struct {
	Kind   LoopDecisionKind `json:"kind"`
	Prompt string           `json:"prompt,omitempty"`
	Reason string           `json:"reason,omitempty"`
	Source string           `json:"source,omitempty"`
}

// WithSource returns a copy of d annotated with an optional internal message source tag.
func (d LoopDecision) WithSource(source string) LoopDecision {
	d.Source = strings.TrimSpace(source)
	return d
}

// ProceedDecision returns a LoopDecision allowing normal loop progression.
func ProceedDecision() LoopDecision {
	return LoopDecision{Kind: LoopDecisionProceed}
}

// ContinueWithPromptDecision returns a LoopDecision injecting prompt and continuing the Run.
func ContinueWithPromptDecision(prompt string) LoopDecision {
	return LoopDecision{Kind: LoopDecisionContinueWithPrompt, Prompt: prompt}
}

// HaltDecision returns a LoopDecision terminating the Run with reason.
func HaltDecision(reason string) LoopDecision {
	return LoopDecision{Kind: LoopDecisionHalt, Reason: reason}
}

// StepHookContext provides read-only run state at the entry of a loop step.
type StepHookContext struct {
	Session  store.Session
	Run      store.Run
	StepNo   int
	MaxSteps int
}

// RunEndHookContext provides read-only run state immediately before a Run commits completed.
type RunEndHookContext struct {
	Session     store.Session
	Run         store.Run
	StepNo      int
	MaxSteps    int
	LastMessage model.Message
}

// LoopHook intercepts step entry and run-completion boundaries in the core main loop
// without creating reverse dependencies from pkg/core onto pkg/tools or pkg/modules/*.
type LoopHook interface {
	BeforeStep(ctx context.Context, info StepHookContext) (LoopDecision, error)
	BeforeRunEnd(ctx context.Context, info RunEndHookContext) (LoopDecision, error)
}

// PostContextHook is an optional extension interface that a LoopHook may implement
// to enforce pre-inference guardrails (such as budget limits after auxiliary compaction
// calls update Run.UsageTotal) without re-running stateful BeforeStep checks like
// stall detection.
type PostContextHook interface {
	AfterContextBuild(ctx context.Context, info StepHookContext) (LoopDecision, error)
}

// ContextHookInput carries read-only session, run, model, provider, static prompt/tool,
// and deep-copied message state presented to ContextHook.BuildContext implementations.
type ContextHookInput struct {
	Session        store.Session
	Run            store.Run
	StepNo         int
	ModelSpec      model.ModelSpec
	Provider       model.Provider
	Messages       []model.Message
	StoredMessages []store.StoredMessage
	Layer1System   string
	Tools          []model.ToolDefinition
	Layer4Prompts  []string
}

// ContextContribution holds optional per-layer additions, read-only Layer 3 message views,
// and auxiliary usage records (such as purpose="compaction" summary calls) contributed by
// a ContextHook without mutating persisted database rows.
type ContextContribution struct {
	Layer1Segments    []string
	Layer2Summary     string
	Layer3Messages    []model.Message
	Layer4Entries     []string
	ExtraUsageRecords []model.UsageRecord
}

// ContextHook extends the 4-layer prompt context assembled before each model call.
type ContextHook interface {
	BuildContext(ctx context.Context, in ContextHookInput) (ContextContribution, error)
}

// CapabilityRegistration declares an attached Runtime Module and/or Pack together with
// an optional shutdown callback invoked during Runtime.Shutdown.
// Close must respect its context or bound its own waits. The runtime waits for
// it to return before closing the event bus and store.
type CapabilityRegistration struct {
	Module string
	Pack   string
	Close  func(context.Context) error
}

// RuntimeCapabilities is the read-only capability summary exposed via Runtime.Capabilities
// for consumption by GET /api/capabilities.
type RuntimeCapabilities struct {
	Modules []string `json:"modules"`
	Packs   []string `json:"packs"`
}

type capabilityCloser struct {
	label   string
	closeFn func(context.Context) error
}

func buildCapabilities(regs []CapabilityRegistration) (RuntimeCapabilities, []capabilityCloser) {
	modSet := map[string]struct{}{coreCapabilityModule: {}}
	packSet := make(map[string]struct{})
	var closers []capabilityCloser

	for i := range regs {
		reg := regs[i]
		if reg.Module != "" {
			modSet[reg.Module] = struct{}{}
		}
		if reg.Pack != "" {
			packSet[reg.Pack] = struct{}{}
		}
		if reg.Close != nil {
			label := reg.Module
			switch {
			case label != "" && reg.Pack != "":
				label = reg.Module + "/" + reg.Pack
			case label == "" && reg.Pack != "":
				label = reg.Pack
			case label == "":
				label = "capability"
			}
			closers = append(closers, capabilityCloser{label: label, closeFn: reg.Close})
		}
	}

	modules := make([]string, 0, len(modSet))
	for m := range modSet {
		modules = append(modules, m)
	}
	slices.Sort(modules)

	packs := make([]string, 0, len(packSet))
	for p := range packSet {
		packs = append(packs, p)
	}
	slices.Sort(packs)

	return RuntimeCapabilities{Modules: modules, Packs: packs}, closers
}

// Capabilities returns a defensive copy of the deduplicated, lexicographically sorted
// runtime modules (always including "core") and registered packs.
func (r *Runtime) Capabilities() RuntimeCapabilities {
	if r == nil {
		return RuntimeCapabilities{Modules: []string{}, Packs: []string{}}
	}
	return RuntimeCapabilities{
		Modules: slices.Clone(r.capabilities.Modules),
		Packs:   slices.Clone(r.capabilities.Packs),
	}
}
