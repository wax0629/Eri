package tool

import (
	"context"
	"fmt"
	"maps"
)

const defaultDenyReason = "denied by policy"

// PolicyVerdict represents the allow/deny outcome produced by a PolicyHook.
type PolicyVerdict string

const (
	// PolicyAllow permits the tool call to proceed.
	PolicyAllow PolicyVerdict = "allow"
	// PolicyDeny blocks the tool call and surfaces Reason as a BLOCKED tool_result.
	PolicyDeny PolicyVerdict = "deny"
)

// IsValid reports whether v is a supported PolicyVerdict.
func (v PolicyVerdict) IsValid() bool { return v == PolicyAllow || v == PolicyDeny }

// PolicyDecision carries the outcome, optional denial reason, originating hook name,
// and structured metadata returned by a PolicyHook.
type PolicyDecision struct {
	Verdict  PolicyVerdict     `json:"verdict"`
	Reason   string            `json:"reason,omitempty"`
	Hook     string            `json:"hook,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// AllowDecision returns an allowing PolicyDecision.
func AllowDecision() PolicyDecision { return PolicyDecision{Verdict: PolicyAllow} }

// DenyDecision returns a denying PolicyDecision with a non-empty reason.
func DenyDecision(reason string) PolicyDecision {
	if reason == "" {
		reason = defaultDenyReason
	}
	return PolicyDecision{Verdict: PolicyDeny, Reason: reason}
}

// IsAllowed reports whether d explicitly allows execution.
func (d PolicyDecision) IsAllowed() bool { return d.Verdict == PolicyAllow }

// IsDenied reports whether d does not allow execution (fail-closed for non-allow verdicts).
func (d PolicyDecision) IsDenied() bool { return d.Verdict != PolicyAllow }

// Clone returns a deep copy of d with an independent Metadata map.
func (d PolicyDecision) Clone() PolicyDecision {
	cp := d
	cp.Metadata = maps.Clone(d.Metadata)
	return cp
}

// PolicyRequest describes a pre-execution tool call presented to PolicyHook evaluators.
type PolicyRequest struct {
	Call                Call        `json:"call"`
	Definition          Definition  `json:"definition"`
	Profile             ToolProfile `json:"profile,omitempty"`
	ResolvedTarget      string      `json:"resolved_target,omitempty"`
	EffectiveSideEffect SideEffect  `json:"effective_side_effect,omitempty"`
}

// Clone returns a deep copy of req with independent Call.Input and Definition.Parameters buffers.
func (req PolicyRequest) Clone() PolicyRequest {
	cp := req
	cp.Call = req.Call.Clone()
	cp.Definition = req.Definition.Clone()
	return cp
}

// ResolvedSideEffect returns the conservative effective SideEffect for this call,
// ensuring statically mutating tools cannot be downgraded to read-only.
func (req PolicyRequest) ResolvedSideEffect() SideEffect {
	return mergeSideEffect(req.Definition.SideEffect, req.EffectiveSideEffect)
}

// PolicyHook evaluates whether a tool invocation is allowed before execution.
type PolicyHook interface {
	Evaluate(ctx context.Context, req PolicyRequest) (PolicyDecision, error)
}

// PolicyHookFunc adapts an ordinary function to the PolicyHook interface.
type PolicyHookFunc func(ctx context.Context, req PolicyRequest) (PolicyDecision, error)

// Evaluate calls f(ctx, req).
func (f PolicyHookFunc) Evaluate(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
	return f(ctx, req)
}

// PolicyChain evaluates an ordered immutable sequence of PolicyHooks.
// The first PolicyDeny, invalid verdict, or error short-circuits remaining hooks.
type PolicyChain struct {
	hooks []PolicyHook
}

// NewPolicyChain returns an immutable PolicyChain ignoring nil hooks.
func NewPolicyChain(hooks ...PolicyHook) *PolicyChain { return (*PolicyChain)(nil).Append(hooks...) }

// Append returns a new PolicyChain containing c's hooks followed by hooks.
func (c *PolicyChain) Append(hooks ...PolicyHook) *PolicyChain {
	var base []PolicyHook
	if c != nil {
		base = c.hooks
	}
	combined := make([]PolicyHook, 0, len(base)+len(hooks))
	combined = append(combined, base...)
	for _, h := range hooks {
		if !isNilValue(h) {
			combined = append(combined, h)
		}
	}
	return &PolicyChain{hooks: combined}
}

// Len returns the number of active hooks in c.
func (c *PolicyChain) Len() int {
	if c == nil {
		return 0
	}
	return len(c.hooks)
}

// Evaluate runs hooks sequentially and short-circuits on cancellation, error,
// invalid decision (fail-closed), or PolicyDeny.
func (c *PolicyChain) Evaluate(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
	if err := ctx.Err(); err != nil {
		return PolicyDecision{}, err
	}
	if c == nil || len(c.hooks) == 0 {
		return AllowDecision(), nil
	}
	final := AllowDecision()
	var mergedMeta map[string]string
	for i, hook := range c.hooks {
		if err := ctx.Err(); err != nil {
			return PolicyDecision{}, err
		}
		dec, err := hook.Evaluate(ctx, req.Clone())
		if err != nil {
			return PolicyDecision{}, fmt.Errorf("policy hook[%d]: %w", i, err)
		}
		if err := ctx.Err(); err != nil {
			return PolicyDecision{}, err
		}
		if !dec.Verdict.IsValid() {
			return PolicyDecision{}, fmt.Errorf("%w: hook[%d] returned %q", ErrInvalidPolicy, i, dec.Verdict)
		}
		if dec.Verdict == PolicyDeny {
			out := dec.Clone()
			if out.Reason == "" {
				out.Reason = defaultDenyReason
			}
			return out, nil
		}
		if dec.Hook != "" {
			final.Hook = dec.Hook
		}
		if dec.Reason != "" {
			final.Reason = dec.Reason
		}
		if len(dec.Metadata) > 0 {
			if mergedMeta == nil {
				mergedMeta = make(map[string]string, len(dec.Metadata))
			}
			maps.Copy(mergedMeta, dec.Metadata)
		}
	}
	final.Metadata = mergedMeta
	return final, nil
}
