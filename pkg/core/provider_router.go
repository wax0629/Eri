package core

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/wax0629/eri/pkg/core/model"
)

// ProviderOverrideWildcard is the Overrides key matching any resolved model
// when no more specific providerID or wireAPI override is configured.
const ProviderOverrideWildcard = "*"

var (
	// ErrModelRequired indicates Resolve received an empty model reference and no default,
	// favorite, or unique configured model could be selected deterministically.
	ErrModelRequired = errors.New("model reference is required")
	// ErrUnsupportedWireAPI indicates a resolved model specifies an unknown or unsupported wire_api.
	ErrUnsupportedWireAPI = errors.New("unsupported wire_api")
	// ErrAuthStoreRequired indicates a wire-protocol provider was requested without a configured AuthStore.
	ErrAuthStoreRequired = errors.New("auth store is required")
	// ErrInvalidProviderRouterConfig indicates NewProviderRouter received invalid configuration.
	ErrInvalidProviderRouterConfig = errors.New("invalid provider router configuration")
)

// ProviderRouterConfig configures a ProviderRouter instance.
// Models and Auth may be nil in pure-override/replay setups; real wire-protocol
// providers require Auth and a resolved ModelSpec from Models or ModelSpecs.
type ProviderRouterConfig struct {
	Models       *model.ModelRegistry
	Auth         *model.AuthStore
	DefaultModel string
	StreamConfig model.StreamClientConfig
	RetryOptions []model.RetryOption
	Overrides    map[string]model.Provider
	ModelSpecs   map[string]model.ModelSpec
}

// ProviderRouter resolves model references into ModelSpec metadata and concrete
// model.Provider instances across all four wire protocols, while supporting
// offline override injection and hot credential resolution via AuthStore.
// ProviderRouter is immutable after construction and safe for concurrent use.
type ProviderRouter struct {
	models         *model.ModelRegistry
	auth           *model.AuthStore
	defaultModel   string
	streamConfig   model.StreamClientConfig
	retryOptions   []model.RetryOption
	overrides      map[string]model.Provider
	modelSpecs     map[string]model.ModelSpec
	sortedSpecKeys []string
}

// NewProviderRouter validates and deep-copies cfg into an immutable, concurrent-safe ProviderRouter.
func NewProviderRouter(cfg ProviderRouterConfig) (*ProviderRouter, error) {
	overrides, err := cloneOverrides(cfg.Overrides)
	if err != nil {
		return nil, err
	}
	modelSpecs, sortedKeys, err := cloneModelSpecs(cfg.ModelSpecs)
	if err != nil {
		return nil, err
	}
	var retryOpts []model.RetryOption
	for _, opt := range cfg.RetryOptions {
		if opt != nil {
			retryOpts = append(retryOpts, opt)
		}
	}
	streamCfg := cfg.StreamConfig
	if streamCfg.HTTPClient != nil {
		cp := *streamCfg.HTTPClient
		streamCfg.HTTPClient = &cp
	}
	return &ProviderRouter{
		models:         cfg.Models,
		auth:           cfg.Auth,
		defaultModel:   strings.TrimSpace(cfg.DefaultModel),
		streamConfig:   streamCfg,
		retryOptions:   retryOpts,
		overrides:      overrides,
		modelSpecs:     modelSpecs,
		sortedSpecKeys: sortedKeys,
	}, nil
}

// Resolve resolves modelRef into a cloned ModelSpec and a ready-to-stream model.Provider.
//
// Empty modelRef falls back to DefaultModel, then Models' first favorite, then Models'
// unique model, otherwise returning ErrModelRequired. Specs resolve from Models first,
// then ModelSpecs (programmatic specs may also back wire providers when Auth is configured),
// or synthesize a minimal spec when an explicit Override matches. Overrides match by
// providerID > wireAPI > "*" and bypass RetryProvider and AuthStore; real wire-protocol
// providers bind AuthStore.AuthProvider dynamically and wrap RetryProvider.
func (r *ProviderRouter) Resolve(modelRef string) (model.ModelSpec, model.Provider, error) {
	if r == nil {
		return model.ModelSpec{}, nil, fmt.Errorf("%w: provider router is nil", ErrInvalidProviderRouterConfig)
	}

	ref := strings.TrimSpace(modelRef)
	if ref == "" {
		ref = r.defaultModel
	}
	if ref == "" {
		spec, err := r.resolveDefaultRegistrySpec()
		if err != nil {
			return model.ModelSpec{}, nil, err
		}
		return r.resolveProviderForSpec(spec)
	}

	spec, matched, err := r.lookupCatalogSpec(ref)
	if err != nil {
		return model.ModelSpec{}, nil, err
	}
	if !matched {
		return r.resolveMinimalOverride(ref)
	}
	return r.resolveProviderForSpec(spec)
}

func (r *ProviderRouter) resolveDefaultRegistrySpec() (model.ModelSpec, error) {
	if r.models == nil {
		return model.ModelSpec{}, ErrModelRequired
	}
	grouped := r.models.GroupedModels()
	if len(grouped.Favorites) > 0 {
		return grouped.Favorites[0].Spec, nil
	}
	if len(grouped.Providers) == 1 && len(grouped.Providers[0].Models) == 1 {
		return grouped.Providers[0].Models[0].Spec, nil
	}
	return model.ModelSpec{}, ErrModelRequired
}

func (r *ProviderRouter) lookupCatalogSpec(ref string) (model.ModelSpec, bool, error) {
	if r.models != nil {
		spec, err := r.models.Resolve(ref)
		if err == nil {
			return spec, true, nil
		}
		if !errors.Is(err, model.ErrModelNotFound) {
			return model.ModelSpec{}, false, err
		}
	}

	spec, ok, err := r.lookupModelSpecOverride(ref)
	if err != nil || !ok {
		return model.ModelSpec{}, false, err
	}
	r.enrichSpecFromRegistryProvider(&spec)
	return spec, true, nil
}

func (r *ProviderRouter) lookupModelSpecOverride(ref string) (model.ModelSpec, bool, error) {
	if len(r.modelSpecs) == 0 {
		return model.ModelSpec{}, false, nil
	}
	if spec, ok := r.modelSpecs[ref]; ok {
		return spec.Clone(), true, nil
	}
	if provID, modID, hasSlash, valid := splitModelRef(ref); hasSlash {
		if !valid {
			return model.ModelSpec{}, false, nil
		}
		if spec, ok := r.modelSpecs[modID]; ok && (spec.Provider == "" || spec.Provider == provID) {
			cp := spec.Clone()
			if cp.Provider == "" {
				cp.Provider = provID
			}
			return cp, true, nil
		}
	}

	var matches []model.ModelSpec
	for _, key := range r.sortedSpecKeys {
		if entry := r.modelSpecs[key]; entry.Model == ref {
			matches = append(matches, entry)
		}
	}
	switch len(matches) {
	case 0:
		return model.ModelSpec{}, false, nil
	case 1:
		return matches[0].Clone(), true, nil
	default:
		return model.ModelSpec{}, false, fmt.Errorf("%w: %q matches %d model specs", model.ErrAmbiguousModel, ref, len(matches))
	}
}

func (r *ProviderRouter) enrichSpecFromRegistryProvider(spec *model.ModelSpec) {
	if r.models == nil || spec.Provider == "" {
		return
	}
	provCfg, ok := r.models.Provider(spec.Provider)
	if !ok {
		return
	}
	if spec.WireAPI == "" {
		spec.WireAPI = provCfg.WireAPI
	}
	if spec.BaseURL == "" {
		spec.BaseURL = provCfg.BaseURL
	}
	if provCfg.Compat != nil {
		spec.Compat = model.ModelConfig{Compat: spec.Compat}.ToSpec(spec.Provider, provCfg).Compat
	}
}

func (r *ProviderRouter) resolveMinimalOverride(ref string) (model.ModelSpec, model.Provider, error) {
	provID, modID, _, valid := splitModelRef(ref)
	if !valid {
		return model.ModelSpec{}, nil, fmt.Errorf("%w: %s", model.ErrModelNotFound, ref)
	}
	candidate := model.ModelSpec{Provider: provID, Model: modID}
	override, matched := r.matchOverride(candidate)
	if !matched {
		return model.ModelSpec{}, nil, fmt.Errorf("%w: %s", model.ErrModelNotFound, ref)
	}
	if candidate.Provider == "" {
		candidate.Provider = strings.TrimSpace(override.Name())
	}
	return candidate, override, nil
}

func (r *ProviderRouter) resolveProviderForSpec(spec model.ModelSpec) (model.ModelSpec, model.Provider, error) {
	if override, ok := r.matchOverride(spec); ok {
		out := spec.Clone()
		if out.Provider == "" {
			out.Provider = strings.TrimSpace(override.Name())
		}
		return out, override, nil
	}
	return r.buildWireProvider(spec)
}

func (r *ProviderRouter) matchOverride(spec model.ModelSpec) (model.Provider, bool) {
	if len(r.overrides) == 0 {
		return nil, false
	}
	for _, key := range [3]string{spec.Provider, string(spec.WireAPI), ProviderOverrideWildcard} {
		if key != "" {
			if prov, ok := r.overrides[key]; ok {
				return prov, true
			}
		}
	}
	return nil, false
}

func (r *ProviderRouter) buildWireProvider(spec model.ModelSpec) (model.ModelSpec, model.Provider, error) {
	if !spec.WireAPI.IsValid() {
		return model.ModelSpec{}, nil, fmt.Errorf("%w: %q", ErrUnsupportedWireAPI, spec.WireAPI)
	}
	if strings.TrimSpace(spec.Provider) == "" {
		return model.ModelSpec{}, nil, fmt.Errorf("%w: model %q has empty provider", model.ErrProviderNotFound, spec.Model)
	}
	if r.auth == nil {
		return model.ModelSpec{}, nil, fmt.Errorf("%w: provider %q requires configured auth store", ErrAuthStoreRequired, spec.Provider)
	}
	authProv, err := r.auth.AuthProvider(spec.Provider, spec.WireAPI)
	if err != nil {
		return model.ModelSpec{}, nil, fmt.Errorf("resolve auth for provider %q: %w", spec.Provider, err)
	}

	var headers map[string]string
	if spec.Compat != nil {
		headers = spec.Compat.Headers
	}
	var base model.Provider
	switch spec.WireAPI {
	case model.WireAPIOpenAICompletions:
		base = model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{
			Name: spec.Provider, BaseURL: spec.BaseURL, Auth: authProv, Compat: spec.Compat, StreamConfig: r.streamConfig,
		})
	case model.WireAPIOpenAIResponses:
		base = model.NewOpenAIResponsesProvider(
			model.WithOpenAIResponsesName(spec.Provider), model.WithOpenAIResponsesBaseURL(spec.BaseURL),
			model.WithOpenAIResponsesAuth(authProv), model.WithOpenAIResponsesHeaders(headers),
			model.WithOpenAIResponsesStreamConfig(r.streamConfig),
		)
	case model.WireAPIAnthropicMessages:
		base = model.NewAnthropicMessagesProvider(
			model.WithAnthropicName(spec.Provider), model.WithAnthropicBaseURL(spec.BaseURL),
			model.WithAnthropicAuth(authProv), model.WithAnthropicHeaders(headers),
			model.WithAnthropicStreamConfig(r.streamConfig),
		)
	case model.WireAPIGoogleGemini:
		base = model.NewGeminiProvider(
			model.WithGeminiName(spec.Provider), model.WithGeminiBaseURL(spec.BaseURL),
			model.WithGeminiAuth(authProv), model.WithGeminiHeaders(headers),
			model.WithGeminiStreamClient(r.streamConfig),
		)
	default:
		return model.ModelSpec{}, nil, fmt.Errorf("%w: %q", ErrUnsupportedWireAPI, spec.WireAPI)
	}
	return spec.Clone(), model.NewRetryProvider(base, r.retryOptions...), nil
}

func cloneOverrides(src map[string]model.Provider) (map[string]model.Provider, error) {
	if len(src) == 0 {
		return nil, nil
	}
	dst := make(map[string]model.Provider, len(src))
	for key, prov := range src {
		if key == "" || strings.ContainsAny(key, "/ \t\r\n") {
			return nil, fmt.Errorf("%w: invalid override key %q", ErrInvalidProviderRouterConfig, key)
		}
		if isNilProvider(prov) {
			return nil, fmt.Errorf("%w: override %q has nil provider", ErrInvalidProviderRouterConfig, key)
		}
		dst[key] = prov
	}
	return dst, nil
}

func cloneModelSpecs(src map[string]model.ModelSpec) (map[string]model.ModelSpec, []string, error) {
	if len(src) == 0 {
		return nil, nil, nil
	}
	dst := make(map[string]model.ModelSpec, len(src))
	keys := make([]string, 0, len(src))
	for key, raw := range src {
		kProv, kMod, hasSlash, valid := splitModelRef(key)
		if !valid {
			return nil, nil, fmt.Errorf("%w: invalid model spec key %q", ErrInvalidProviderRouterConfig, key)
		}
		spec := raw.Clone()
		spec.Provider, spec.Model = strings.TrimSpace(spec.Provider), strings.TrimSpace(spec.Model)
		if hasSlash && spec.Provider == "" {
			spec.Provider = kProv
		}
		if spec.Model == "" {
			spec.Model = kMod
		}
		dst[key] = spec
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return dst, keys, nil
}

func splitModelRef(ref string) (providerID, modelID string, hasSlash, valid bool) {
	if ref == "" || strings.TrimSpace(ref) != ref {
		return "", "", false, false
	}
	if prov, mod, ok := strings.Cut(ref, "/"); ok {
		if prov == "" || mod == "" || strings.TrimSpace(prov) != prov || strings.TrimSpace(mod) != mod {
			return "", "", true, false
		}
		return prov, mod, true, true
	}
	return "", ref, false, true
}

func isNilProvider(p model.Provider) bool {
	if p == nil {
		return true
	}
	v := reflect.ValueOf(p)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}
