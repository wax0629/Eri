package core

import (
	"context"
	"slices"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const coreCapabilityModule = "core"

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

// ContextHookInput carries read-only session, run, model, and deep-copied message state
// presented to ContextHook.BuildContext implementations.
type ContextHookInput struct {
	Session   store.Session
	Run       store.Run
	StepNo    int
	ModelSpec model.ModelSpec
	Messages  []model.Message
}

// ContextContribution holds optional per-layer additions or read-only Layer 3 message views
// contributed by a ContextHook without mutating persisted database rows.
type ContextContribution struct {
	Layer1Segments []string
	Layer2Summary  string
	Layer3Messages []model.Message
	Layer4Entries  []string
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
