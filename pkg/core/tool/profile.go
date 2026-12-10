package tool

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

const profilePolicyHookName = "profile"

// ToolProfile controls which registered tools are exposed to a Run.
//
//nolint:revive // ToolProfile is the canonical type name specified in Issues #5, #6, and #41.
type ToolProfile string

const (
	// ToolProfileFull exposes all registered tools without profile restrictions.
	ToolProfileFull ToolProfile = "full"
	// ToolProfileDream exposes SideEffectReadOnly tools plus mutating memory_* tools
	// (external MCP tools remain excluded by default via SideEffectUnknown; callers
	// can further restrict exposed tools with WithDenyTools or WithFilterPredicate).
	ToolProfileDream ToolProfile = "dream"
	// ToolProfileReadOnly exposes strictly read-only tools (plus any explicitly allowlisted
	// read-only unknown-side-effect dispatch tools enforced per call by PolicyHook).
	ToolProfileReadOnly ToolProfile = "readonly"
)

// IsValid reports whether p is a supported ToolProfile.
func (p ToolProfile) IsValid() bool {
	return p == ToolProfileFull || p == ToolProfileDream || p == ToolProfileReadOnly
}

// Allows reports whether def satisfies p's baseline safety boundary without overrides.
func (p ToolProfile) Allows(def Definition) bool { return profileAllows(p, def, nil) }

type filterConfig struct {
	allow           map[string]struct{}
	hasAllow        bool
	deny            map[string]struct{}
	readOnlyUnknown map[string]struct{}
	predicates      []func(Definition) bool
}

// FilterOption customizes tool selection within a ToolProfile's safety boundary.
type FilterOption func(*filterConfig)

// WithAllowTools restricts filtered results to tools whose names are in names.
func WithAllowTools(names ...string) FilterOption {
	copied := slices.Clone(names)
	return func(cfg *filterConfig) {
		cfg.hasAllow = true
		addToSet(&cfg.allow, copied)
	}
}

// WithDenyTools excludes the named tools across all profiles (including ToolProfileFull).
func WithDenyTools(names ...string) FilterOption {
	copied := slices.Clone(names)
	return func(cfg *filterConfig) { addToSet(&cfg.deny, copied) }
}

// WithAllowReadOnlyUnknown explicitly permits named tools with SideEffectUnknown
// (e.g. call_mcp_tool when local read-only MCP targets are allowlisted) under
// ToolProfileReadOnly and ToolProfileDream. It never permits SideEffectMutating under readonly.
func WithAllowReadOnlyUnknown(names ...string) FilterOption {
	copied := slices.Clone(names)
	return func(cfg *filterConfig) { addToSet(&cfg.readOnlyUnknown, copied) }
}

// WithFilterPredicate applies an additional custom filter predicate.
func WithFilterPredicate(fn func(Definition) bool) FilterOption {
	return func(cfg *filterConfig) {
		if fn != nil {
			cfg.predicates = append(cfg.predicates, fn)
		}
	}
}

// FilterDefinitions filters defs according to profile and optional FilterOptions,
// returning deep-cloned Definitions in the input slice order.
func FilterDefinitions(defs []Definition, profile ToolProfile, opts ...FilterOption) ([]Definition, error) {
	if !profile.IsValid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidProfile, profile)
	}
	cfg := buildFilterConfig(opts)
	out := make([]Definition, 0, len(defs))
	for i := range defs {
		def := defs[i]
		if !matchesFilter(&cfg, profile, def) {
			continue
		}
		out = append(out, def.Clone())
	}
	return out, nil
}

// NewProfilePolicyHook returns a concurrency-safe PolicyHook that enforces
// req.Profile and opts per tool invocation using the same filter rules as
// FilterDefinitions. Under ToolProfileReadOnly and ToolProfileDream, calls to
// allowlisted SideEffectUnknown dispatch tools (and statically read-only tools)
// must resolve to SideEffectReadOnly on the specific call.
func NewProfilePolicyHook(opts ...FilterOption) PolicyHook {
	cfg := buildFilterConfig(opts)
	return PolicyHookFunc(func(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
		if err := ctx.Err(); err != nil {
			return PolicyDecision{}, err
		}
		if !req.Profile.IsValid() {
			return PolicyDecision{}, fmt.Errorf("%w: %q", ErrInvalidProfile, req.Profile)
		}
		if err := validateToolName(req.Definition.Name); err != nil {
			return PolicyDecision{}, err
		}
		if req.Call.ToolName != req.Definition.Name {
			return PolicyDecision{}, fmt.Errorf("%w: call tool %q does not match definition %q", ErrInvalidTool, req.Call.ToolName, req.Definition.Name)
		}
		if !matchesFilter(&cfg, req.Profile, req.Definition) {
			return PolicyDecision{
				Verdict: PolicyDeny,
				Hook:    profilePolicyHookName,
				Reason:  fmt.Sprintf("tool %q is not allowed under profile %q", req.Definition.Name, req.Profile),
			}, nil
		}
		resolved := req.ResolvedSideEffect()
		if !profileAllowsResolvedSideEffect(req.Profile, req.Definition, resolved) {
			return PolicyDecision{
				Verdict: PolicyDeny,
				Hook:    profilePolicyHookName,
				Reason:  fmt.Sprintf("tool %q with resolved side_effect %q is not allowed under profile %q", req.Definition.Name, resolved, req.Profile),
			}, nil
		}
		return PolicyDecision{Verdict: PolicyAllow, Hook: profilePolicyHookName}, nil
	})
}

func buildFilterConfig(opts []FilterOption) filterConfig {
	var cfg filterConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func matchesFilter(cfg *filterConfig, profile ToolProfile, def Definition) bool {
	if _, denied := cfg.deny[def.Name]; denied {
		return false
	}
	if cfg.hasAllow {
		if _, allowed := cfg.allow[def.Name]; !allowed {
			return false
		}
	}
	if !profileAllows(profile, def, cfg.readOnlyUnknown) {
		return false
	}
	for _, pred := range cfg.predicates {
		if !pred(def.Clone()) {
			return false
		}
	}
	return true
}

func profileAllows(profile ToolProfile, def Definition, readOnlyUnknown map[string]struct{}) bool {
	switch profile {
	case ToolProfileFull:
		return def.SideEffect.IsValid()
	case ToolProfileDream:
		if def.SideEffect == SideEffectMutating && isMemoryToolName(def.Name) {
			return true
		}
		return isReadOnlyOrAllowlisted(def, readOnlyUnknown)
	case ToolProfileReadOnly:
		return isReadOnlyOrAllowlisted(def, readOnlyUnknown)
	default:
		return false
	}
}

func profileAllowsResolvedSideEffect(profile ToolProfile, def Definition, resolved SideEffect) bool {
	switch profile {
	case ToolProfileFull:
		return true
	case ToolProfileDream:
		if def.SideEffect == SideEffectMutating && isMemoryToolName(def.Name) {
			return resolved == SideEffectMutating
		}
		return resolved.IsReadOnly()
	case ToolProfileReadOnly:
		return resolved.IsReadOnly()
	default:
		return false
	}
}

func isMemoryToolName(name string) bool {
	return len(name) > len("memory_") && strings.HasPrefix(name, "memory_")
}

func isReadOnlyOrAllowlisted(def Definition, readOnlyUnknown map[string]struct{}) bool {
	if def.SideEffect.IsReadOnly() {
		return true
	}
	if def.SideEffect != SideEffectUnknown || len(readOnlyUnknown) == 0 {
		return false
	}
	_, ok := readOnlyUnknown[def.Name]
	return ok
}

func addToSet(dst *map[string]struct{}, names []string) {
	if *dst == nil {
		*dst = make(map[string]struct{}, len(names))
	}
	for _, name := range names {
		if name != "" {
			(*dst)[name] = struct{}{}
		}
	}
}
