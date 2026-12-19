package model

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
)

const (
	// CurrentModelsConfigVersion is the current schema version written to models.json.
	CurrentModelsConfigVersion = 1

	// DefaultContextWindow is the default context window assumed for unknown models
	// that do not have an explicit context_window configured (aligned with Slice 2D 272K baseline).
	DefaultContextWindow = 272000

	defaultUnknownContextWindow = DefaultContextWindow
	defaultUnknownMaxOutput     = 8192
)

var (
	// ErrInvalidModelConfig indicates malformed or invalid models.json data.
	ErrInvalidModelConfig = errors.New("invalid model registry configuration")
	// ErrProviderNotFound indicates the requested provider ID does not exist in models.json.
	ErrProviderNotFound = errors.New("provider not found")
	// ErrModelNotFound indicates the requested model ID does not exist under the provider.
	ErrModelNotFound = errors.New("model not found")
	// ErrAmbiguousModel indicates an unqualified model ID matches multiple providers.
	ErrAmbiguousModel = errors.New("ambiguous model reference across multiple providers")
	// ErrProviderModified indicates the provider configuration changed concurrently during model discovery.
	ErrProviderModified = errors.New("provider configuration changed during discovery")
)

var thinkingOrder = []ThinkingLevel{
	ThinkingLevelOff,
	ThinkingLevelLow,
	ThinkingLevelMedium,
	ThinkingLevelHigh,
	ThinkingLevelXHigh,
	ThinkingLevelMax,
	ThinkingLevelUltra,
}

// ModelsConfig represents the on-disk schema of ~/.eri/models.json (non-sensitive metadata).
type ModelsConfig struct {
	Version   int                       `json:"version"`
	Favorites []string                  `json:"favorites"`
	Providers map[string]ProviderConfig `json:"providers"`
}

// Clone returns a deep copy of c.
func (c ModelsConfig) Clone() ModelsConfig {
	cp := ModelsConfig{
		Version:   c.Version,
		Favorites: cloneSlice(c.Favorites),
		Providers: make(map[string]ProviderConfig, len(c.Providers)),
	}
	if cp.Favorites == nil {
		cp.Favorites = []string{}
	}
	for k, v := range c.Providers {
		cp.Providers[k] = v.Clone()
	}
	return cp
}

// Validate checks schema invariants across providers, models, pricing, and thinking maps.
func (c ModelsConfig) Validate() error {
	if c.Version != CurrentModelsConfigVersion {
		return fmt.Errorf("%w: unsupported models.json version %d", ErrInvalidModelConfig, c.Version)
	}
	for provID, prov := range c.Providers {
		if err := validateProviderID(provID); err != nil {
			return err
		}
		if err := prov.Validate(provID); err != nil {
			return err
		}
	}
	return nil
}

// ProviderConfig defines one LLM provider entry and its configured models in models.json.
type ProviderConfig struct {
	Name    string        `json:"name,omitempty"`
	WireAPI WireAPI       `json:"wire_api"`
	BaseURL string        `json:"base_url,omitempty"`
	Compat  *CompatConfig `json:"compat,omitempty"`
	Models  []ModelConfig `json:"models"`
}

// Clone returns a deep copy of p.
func (p ProviderConfig) Clone() ProviderConfig {
	cp := p
	cp.Compat = p.Compat.Clone()
	if p.Models != nil {
		cp.Models = make([]ModelConfig, len(p.Models))
		for i := range p.Models {
			cp.Models[i] = p.Models[i].Clone()
		}
	} else {
		cp.Models = []ModelConfig{}
	}
	return cp
}

// Validate checks provider-level and per-model invariants.
func (p ProviderConfig) Validate(providerID string) error {
	if !p.WireAPI.IsValid() {
		return fmt.Errorf("%w: provider %q has invalid wire_api %q", ErrInvalidModelConfig, providerID, p.WireAPI)
	}
	if p.BaseURL != "" {
		if err := validateHTTPBaseURL(p.BaseURL); err != nil {
			return fmt.Errorf("%w: provider %q base_url: %w", ErrInvalidModelConfig, providerID, err)
		}
	}
	if err := validateCompatConfig(p.Compat); err != nil {
		return fmt.Errorf("provider %q compat: %w", providerID, err)
	}
	seen := make(map[string]struct{}, len(p.Models))
	for i := range p.Models {
		m := p.Models[i]
		if err := m.Validate(); err != nil {
			return fmt.Errorf("provider %q model[%d]: %w", providerID, i, err)
		}
		if _, dup := seen[m.ID]; dup {
			return fmt.Errorf("%w: provider %q has duplicate model id %q", ErrInvalidModelConfig, providerID, m.ID)
		}
		seen[m.ID] = struct{}{}
	}
	return nil
}

// ModelConfig defines one model entry inside ProviderConfig.Models.
//
//nolint:revive // ModelConfig is the canonical schema type name specified in Issue #24.
type ModelConfig struct {
	ID                string                    `json:"id"`
	DisplayName       string                    `json:"display_name,omitempty"`
	WireAPI           WireAPI                   `json:"wire_api,omitempty"`
	ContextWindow     int                       `json:"context_window,omitempty"`
	MaxOutput         int                       `json:"max_output,omitempty"`
	SupportsTools     *bool                     `json:"supports_tools,omitempty"`
	Inputs            []string                  `json:"inputs,omitempty"`
	Reasoning         *bool                     `json:"reasoning,omitempty"`
	DefaultThinking   ThinkingLevel             `json:"default_thinking,omitempty"`
	ThinkingLevelMap  map[ThinkingLevel]*string `json:"thinking_level_map,omitempty"`
	ThinkingMapSource ThinkingMapSource         `json:"thinking_map_source,omitempty"`
	Pricing           *Pricing                  `json:"pricing,omitempty"`
	Compat            *CompatConfig             `json:"compat,omitempty"`
}

// Clone returns a deep copy of m.
func (m ModelConfig) Clone() ModelConfig {
	cp := m
	cp.SupportsTools = clonePtr(m.SupportsTools)
	cp.Inputs = cloneSlice(m.Inputs)
	cp.Reasoning = clonePtr(m.Reasoning)
	cp.ThinkingLevelMap = cloneThinkingLevelMap(m.ThinkingLevelMap)
	cp.Pricing = m.Pricing.Clone()
	cp.Compat = m.Compat.Clone()
	return cp
}

// Validate checks a single ModelConfig entry.
func (m ModelConfig) Validate() error {
	if err := validateModelID(m.ID); err != nil {
		return err
	}
	if m.WireAPI != "" && !m.WireAPI.IsValid() {
		return fmt.Errorf("%w: model %q has invalid wire_api %q", ErrInvalidModelConfig, m.ID, m.WireAPI)
	}
	if m.ContextWindow < 0 {
		return fmt.Errorf("%w: model %q context_window must be >= 0", ErrInvalidModelConfig, m.ID)
	}
	if m.MaxOutput < 0 {
		return fmt.Errorf("%w: model %q max_output must be >= 0", ErrInvalidModelConfig, m.ID)
	}
	if m.DefaultThinking != "" && !m.DefaultThinking.IsValid() {
		return fmt.Errorf("%w: model %q has invalid default_thinking %q", ErrInvalidModelConfig, m.ID, m.DefaultThinking)
	}
	if m.ThinkingMapSource != "" && !m.ThinkingMapSource.IsValid() {
		return fmt.Errorf("%w: model %q has invalid thinking_map_source %q", ErrInvalidModelConfig, m.ID, m.ThinkingMapSource)
	}
	for lvl := range m.ThinkingLevelMap {
		if !lvl.IsValid() {
			return fmt.Errorf("%w: model %q has invalid thinking level %q", ErrInvalidModelConfig, m.ID, lvl)
		}
	}
	if m.Pricing != nil {
		if err := validatePricing(m.Pricing); err != nil {
			return fmt.Errorf("model %q pricing: %w", m.ID, err)
		}
	}
	if err := validateCompatConfig(m.Compat); err != nil {
		return fmt.Errorf("model %q compat: %w", m.ID, err)
	}
	return nil
}

// ToSpec resolves a ModelConfig with its parent ProviderConfig into a runtime ModelSpec.
func (m ModelConfig) ToSpec(providerID string, prov ProviderConfig) ModelSpec {
	wireAPI := m.WireAPI
	if wireAPI == "" {
		wireAPI = prov.WireAPI
	}
	contextWindow := m.ContextWindow
	if contextWindow <= 0 {
		contextWindow = DefaultContextWindow
	}
	return ModelSpec{
		Provider:          providerID,
		Model:             m.ID,
		WireAPI:           wireAPI,
		BaseURL:           prov.BaseURL,
		DisplayName:       m.DisplayName,
		ContextWindow:     contextWindow,
		MaxOutput:         m.MaxOutput,
		SupportsTools:     boolValue(m.SupportsTools),
		Inputs:            cloneSlice(m.Inputs),
		Reasoning:         boolValue(m.Reasoning),
		DefaultThinking:   m.DefaultThinking,
		ThinkingLevelMap:  cloneThinkingLevelMap(m.ThinkingLevelMap),
		ThinkingMapSource: m.ThinkingMapSource,
		Pricing:           m.Pricing.Clone(),
		Compat:            mergeCompatConfig(prov.Compat, m.Compat),
	}
}

// CatalogEntry pairs a canonical model reference ("<provider>/<model>") with its resolved ModelSpec.
type CatalogEntry struct {
	Ref        string    `json:"ref"`
	ProviderID string    `json:"provider_id"`
	Spec       ModelSpec `json:"spec"`
}

// ProviderModelGroup represents one non-favorite provider section in the model selector.
type ProviderModelGroup struct {
	ProviderID   string         `json:"provider_id"`
	ProviderName string         `json:"provider_name"`
	Models       []CatalogEntry `json:"models"`
}

// GroupedModels represents the model selector hierarchy: Favorites pinned first, remaining models grouped by Provider.
type GroupedModels struct {
	Favorites []CatalogEntry       `json:"favorites"`
	Providers []ProviderModelGroup `json:"providers"`
}

// FormatModelRef builds the canonical "<provider>/<model>" reference key.
func FormatModelRef(providerID, modelID string) string {
	return providerID + "/" + modelID
}

// ClampThinkingLevel silently clamps desired down to the highest ThinkingLevel supported by spec
// that does not exceed desired. Non-reasoning models always clamp to ThinkingLevelOff.
func ClampThinkingLevel(spec ModelSpec, desired ThinkingLevel) ThinkingLevel {
	if !spec.Reasoning {
		return ThinkingLevelOff
	}
	if !desired.IsValid() {
		if spec.DefaultThinking.IsValid() {
			desired = spec.DefaultThinking
		} else {
			return ThinkingLevelOff
		}
	}
	if desired == ThinkingLevelOff {
		return ThinkingLevelOff
	}

	desiredRank := thinkingLevelRank(desired)
	for rank := desiredRank; rank >= 1; rank-- {
		lvl := thinkingOrder[rank]
		if spec.ThinkingLevelMap != nil {
			if mapped, ok := spec.ThinkingLevelMap[lvl]; ok && mapped != nil && strings.TrimSpace(*mapped) != "" {
				return lvl
			}
		}
	}
	return ThinkingLevelOff
}

// ResolveThinkingParam clamps desired against spec and returns the clamped level,
// upstream parameter string, and whether an explicit upstream mapping exists.
func ResolveThinkingParam(spec ModelSpec, desired ThinkingLevel) (ThinkingLevel, string, bool) {
	if desired == "" && spec.DefaultThinking.IsValid() {
		desired = spec.DefaultThinking
	}
	clamped := ClampThinkingLevel(spec, desired)
	if spec.ThinkingLevelMap != nil {
		if mapped, ok := spec.ThinkingLevelMap[clamped]; ok && mapped != nil && strings.TrimSpace(*mapped) != "" {
			return clamped, *mapped, true
		}
	}
	return clamped, "", false
}

func thinkingLevelRank(lvl ThinkingLevel) int {
	for i, candidate := range thinkingOrder {
		if candidate == lvl {
			return i
		}
	}
	return 0
}

// ModelRegistry provides concurrent-safe access, hot-reload, and atomic persistence for models.json.
//
//nolint:revive // ModelRegistry is the canonical type name specified in Issue #24.
type ModelRegistry struct {
	mu           sync.RWMutex
	path         string
	cfg          ModelsConfig
	revSeq       uint64
	providerRevs map[string]uint64
}

// OpenModelRegistry loads models.json from path, initializing an empty v1 config if missing.
func OpenModelRegistry(path string) (*ModelRegistry, error) {
	cleanPath := filepath.Clean(path)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("%w: empty models.json path", ErrInvalidModelConfig)
	}
	r := &ModelRegistry{
		path:         cleanPath,
		providerRevs: make(map[string]uint64),
	}
	if err := r.loadOrInit(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *ModelRegistry) loadOrInit() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, err := os.Lstat(r.path); errors.Is(err, os.ErrNotExist) {
		initCfg := ModelsConfig{
			Version:   CurrentModelsConfigVersion,
			Favorites: []string{},
			Providers: make(map[string]ProviderConfig),
		}
		created, createErr := createExclusiveJSON(r.path, initCfg, configFilePerm, false)
		if createErr != nil {
			return createErr
		}
		if created {
			r.cfg = initCfg
			r.bumpAllProviderRevsLocked()
			return nil
		}
	} else if err != nil {
		return fmt.Errorf("stat %s: %w", r.path, err)
	}

	cfg, err := readAndValidateModelsFile(r.path)
	if err != nil {
		return err
	}
	r.cfg = cfg
	r.bumpAllProviderRevsLocked()
	return nil
}

// Reload re-reads models.json from disk and swaps the in-memory registry on success.
func (r *ModelRegistry) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cfg, err := readAndValidateModelsFile(r.path)
	if err != nil {
		return err
	}
	r.cfg = cfg
	r.bumpAllProviderRevsLocked()
	return nil
}

// Path returns the cleaned filesystem path of models.json.
func (r *ModelRegistry) Path() string {
	return r.path
}

// Config returns a deep copy of the current models.json configuration.
func (r *ModelRegistry) Config() ModelsConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Clone()
}

// SaveConfig validates and atomically replaces models.json on disk and in memory.
func (r *ModelRegistry) SaveConfig(cfg ModelsConfig) error {
	next := cfg.Clone()
	if next.Version == 0 {
		next.Version = CurrentModelsConfigVersion
	}
	if err := next.Validate(); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if err := atomicWriteJSON(r.path, next, configFilePerm, false); err != nil {
		return err
	}
	r.cfg = next
	r.bumpAllProviderRevsLocked()
	return nil
}

// UpsertProvider adds or replaces a provider entry and atomically persists models.json.
func (r *ModelRegistry) UpsertProvider(providerID string, cfg ProviderConfig) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}
	prov := cfg.Clone()
	if prov.Name == "" {
		prov.Name = providerID
	}

	return r.mutateWithPostCommit(func(next *ModelsConfig) error {
		next.Providers[providerID] = prov
		return nil
	}, func() {
		r.bumpProviderRevLocked(providerID)
	})
}

// DeleteProvider removes providerID (and clears matching favorites) and atomically persists models.json.
func (r *ModelRegistry) DeleteProvider(providerID string) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}

	return r.mutateWithPostCommit(func(next *ModelsConfig) error {
		if _, exists := next.Providers[providerID]; !exists {
			return fmt.Errorf("%w: %s", ErrProviderNotFound, providerID)
		}
		sortedIDs := sortedProviderIDs(next.Providers)
		prefix := providerID + "/"
		filtered := make([]string, 0, len(next.Favorites))
		for _, fav := range next.Favorites {
			if entry, ok := resolveFavoriteEntry(next.Providers, sortedIDs, fav); ok {
				if entry.ProviderID == providerID {
					continue
				}
				filtered = append(filtered, fav)
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(fav), prefix) {
				continue
			}
			filtered = append(filtered, fav)
		}
		delete(next.Providers, providerID)
		next.Favorites = filtered
		return nil
	}, func() {
		delete(r.providerRevs, providerID)
	})
}

// UpsertModel adds or updates a single model under providerID and atomically persists models.json.
func (r *ModelRegistry) UpsertModel(providerID string, modelCfg ModelConfig) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}
	m := modelCfg.Clone()

	return r.mutateWithPostCommit(func(next *ModelsConfig) error {
		prov, exists := next.Providers[providerID]
		if !exists {
			return fmt.Errorf("%w: %s", ErrProviderNotFound, providerID)
		}
		replaced := false
		for i := range prov.Models {
			if prov.Models[i].ID == m.ID {
				prov.Models[i] = m
				replaced = true
				break
			}
		}
		if !replaced {
			prov.Models = append(prov.Models, m)
		}
		next.Providers[providerID] = prov
		return nil
	}, func() {
		r.bumpProviderRevLocked(providerID)
	})
}

// DeleteModel removes modelID from providerID and atomically persists models.json.
func (r *ModelRegistry) DeleteModel(providerID, modelID string) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}
	if err := validateModelID(modelID); err != nil {
		return err
	}

	return r.mutateWithPostCommit(func(next *ModelsConfig) error {
		prov, exists := next.Providers[providerID]
		if !exists {
			return fmt.Errorf("%w: %s", ErrProviderNotFound, providerID)
		}
		idx := -1
		for i := range prov.Models {
			if prov.Models[i].ID == modelID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("%w: %s/%s", ErrModelNotFound, providerID, modelID)
		}

		sortedIDs := sortedProviderIDs(next.Providers)
		targetRef := FormatModelRef(providerID, modelID)
		filtered := make([]string, 0, len(next.Favorites))
		for _, fav := range next.Favorites {
			if entry, ok := resolveFavoriteEntry(next.Providers, sortedIDs, fav); ok {
				if entry.Ref == targetRef {
					continue
				}
				filtered = append(filtered, fav)
				continue
			}
			if strings.TrimSpace(fav) == targetRef {
				continue
			}
			filtered = append(filtered, fav)
		}

		prov.Models = append(prov.Models[:idx], prov.Models[idx+1:]...)
		next.Providers[providerID] = prov
		next.Favorites = filtered
		return nil
	}, func() {
		r.bumpProviderRevLocked(providerID)
	})
}

// SetThinkingLevelMap manually updates a model's ThinkingLevelMap and locks thinking_map_source to "user"
// so future automatic inference will not overwrite it.
func (r *ModelRegistry) SetThinkingLevelMap(providerID, modelID string, levelMap map[ThinkingLevel]*string) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}
	if err := validateModelID(modelID); err != nil {
		return err
	}

	return r.mutateWithPostCommit(func(next *ModelsConfig) error {
		prov, exists := next.Providers[providerID]
		if !exists {
			return fmt.Errorf("%w: %s", ErrProviderNotFound, providerID)
		}
		idx := -1
		for i := range prov.Models {
			if prov.Models[i].ID == modelID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("%w: %s/%s", ErrModelNotFound, providerID, modelID)
		}
		m := prov.Models[idx].Clone()
		m.ThinkingLevelMap = cloneThinkingLevelMap(levelMap)
		m.ThinkingMapSource = ThinkingMapSourceUser
		prov.Models[idx] = m
		next.Providers[providerID] = prov
		return nil
	}, func() {
		r.bumpProviderRevLocked(providerID)
	})
}

// SetFavorites replaces the ordered favorites list and atomically persists models.json.
func (r *ModelRegistry) SetFavorites(favorites []string) error {
	cp := cloneSlice(favorites)
	if cp == nil {
		cp = []string{}
	}
	return r.mutate(func(next *ModelsConfig) error {
		next.Favorites = cp
		return nil
	})
}

// MergeDiscoveredModels merges discovered/inferred models into providerID while preserving manual overrides
// and locking any model whose thinking_map_source is "user".
func (r *ModelRegistry) MergeDiscoveredModels(providerID string, discovered []ModelConfig) error {
	return r.mergeDiscoveredModels(providerID, 0, false, discovered)
}

func (r *ModelRegistry) mergeDiscoveredModelsWithRev(providerID string, expectedRev uint64, discovered []ModelConfig) error {
	return r.mergeDiscoveredModels(providerID, expectedRev, true, discovered)
}

func (r *ModelRegistry) mergeDiscoveredModels(providerID string, expectedRev uint64, checkRev bool, discovered []ModelConfig) error {
	if err := validateProviderID(providerID); err != nil {
		return err
	}

	return r.mutateWithPostCommit(func(next *ModelsConfig) error {
		prov, exists := next.Providers[providerID]
		if !exists {
			return fmt.Errorf("%w: %s", ErrProviderNotFound, providerID)
		}
		if checkRev && r.providerRevs[providerID] != expectedRev {
			return fmt.Errorf("%w: %s", ErrProviderModified, providerID)
		}
		indexByID := make(map[string]int, len(prov.Models))
		for i := range prov.Models {
			indexByID[prov.Models[i].ID] = i
		}
		for i := range discovered {
			inferred := discovered[i].Clone()
			if existingIdx, ok := indexByID[inferred.ID]; ok {
				prov.Models[existingIdx] = MergeModelConfig(prov.Models[existingIdx], inferred)
			} else {
				indexByID[inferred.ID] = len(prov.Models)
				prov.Models = append(prov.Models, inferred)
			}
		}
		next.Providers[providerID] = prov
		return nil
	}, func() {
		r.bumpProviderRevLocked(providerID)
	})
}

func (r *ModelRegistry) bumpProviderRevLocked(providerID string) {
	r.revSeq++
	r.providerRevs[providerID] = r.revSeq
}

func validateModelID(modelID string) error {
	if modelID == "" || strings.TrimSpace(modelID) != modelID || strings.ContainsFunc(modelID, unicode.IsControl) {
		return fmt.Errorf("%w: model id %q must not be empty, contain control characters, or have leading/trailing whitespace", ErrInvalidModelConfig, modelID)
	}
	return nil
}

func (r *ModelRegistry) bumpAllProviderRevsLocked() {
	nextRevs := make(map[string]uint64, len(r.cfg.Providers))
	for id := range r.cfg.Providers {
		r.revSeq++
		nextRevs[id] = r.revSeq
	}
	r.providerRevs = nextRevs
}

func (r *ModelRegistry) providerSnapshot(providerID string) (ProviderConfig, uint64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	prov, ok := r.cfg.Providers[providerID]
	if !ok {
		return ProviderConfig{}, 0, false
	}
	return prov.Clone(), r.providerRevs[providerID], true
}

func (r *ModelRegistry) mutate(fn func(*ModelsConfig) error) error {
	return r.mutateWithPostCommit(fn, nil)
}

func (r *ModelRegistry) mutateWithPostCommit(fn func(*ModelsConfig) error, postCommit func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	next := r.cfg.Clone()
	next.Version = CurrentModelsConfigVersion
	if err := fn(&next); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	if err := atomicWriteJSON(r.path, next, configFilePerm, false); err != nil {
		return err
	}
	r.cfg = next
	if postCommit != nil {
		postCommit()
	}
	return nil
}

// Provider returns a deep copy of providerID's configuration.
func (r *ModelRegistry) Provider(providerID string) (ProviderConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	prov, ok := r.cfg.Providers[providerID]
	if !ok {
		return ProviderConfig{}, false
	}
	return prov.Clone(), true
}

// Model looks up an exact (providerID, modelID) pair and returns its resolved ModelSpec.
func (r *ModelRegistry) Model(providerID, modelID string) (ModelSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	prov, ok := r.cfg.Providers[providerID]
	if !ok {
		return ModelSpec{}, false
	}
	for i := range prov.Models {
		if prov.Models[i].ID == modelID {
			return prov.Models[i].ToSpec(providerID, prov), true
		}
	}
	return ModelSpec{}, false
}

// Resolve resolves either a canonical "<provider>/<model>" reference or a unique bare model ID.
func (r *ModelRegistry) Resolve(ref string) (ModelSpec, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return ModelSpec{}, ErrModelNotFound
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if provID, modID, hasSlash := strings.Cut(trimmed, "/"); hasSlash {
		if prov, exists := r.cfg.Providers[provID]; exists {
			for i := range prov.Models {
				if prov.Models[i].ID == modID {
					return prov.Models[i].ToSpec(provID, prov), nil
				}
			}
		}
	}

	var matches []ModelSpec
	for _, provID := range sortedProviderIDs(r.cfg.Providers) {
		prov := r.cfg.Providers[provID]
		for i := range prov.Models {
			if prov.Models[i].ID == trimmed {
				matches = append(matches, prov.Models[i].ToSpec(provID, prov))
			}
		}
	}
	switch len(matches) {
	case 0:
		return ModelSpec{}, fmt.Errorf("%w: %s", ErrModelNotFound, trimmed)
	case 1:
		return matches[0], nil
	default:
		return ModelSpec{}, fmt.Errorf("%w: %q matches %d providers", ErrAmbiguousModel, trimmed, len(matches))
	}
}

// Models returns all configured models across providers sorted deterministically by provider ID.
func (r *ModelRegistry) Models() []ModelSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var out []ModelSpec
	for _, provID := range sortedProviderIDs(r.cfg.Providers) {
		prov := r.cfg.Providers[provID]
		for i := range prov.Models {
			out = append(out, prov.Models[i].ToSpec(provID, prov))
		}
	}
	if out == nil {
		return []ModelSpec{}
	}
	return out
}

// GroupedModels returns models grouped with Favorites pinned in configured order at top
// and all remaining models grouped under their Provider.
func (r *ModelRegistry) GroupedModels() GroupedModels {
	r.mu.RLock()
	defer r.mu.RUnlock()

	provIDs := sortedProviderIDs(r.cfg.Providers)
	favored := make(map[string]struct{})
	favorites := make([]CatalogEntry, 0, len(r.cfg.Favorites))

	for _, fav := range r.cfg.Favorites {
		entry, ok := resolveFavoriteEntry(r.cfg.Providers, provIDs, fav)
		if !ok {
			continue
		}
		if _, dup := favored[entry.Ref]; dup {
			continue
		}
		favored[entry.Ref] = struct{}{}
		favorites = append(favorites, entry)
	}

	providers := make([]ProviderModelGroup, 0, len(provIDs))
	for _, provID := range provIDs {
		prov := r.cfg.Providers[provID]
		var remaining []CatalogEntry
		for i := range prov.Models {
			ref := FormatModelRef(provID, prov.Models[i].ID)
			if _, isFav := favored[ref]; isFav {
				continue
			}
			remaining = append(remaining, CatalogEntry{
				Ref:        ref,
				ProviderID: provID,
				Spec:       prov.Models[i].ToSpec(provID, prov),
			})
		}
		if len(remaining) == 0 {
			continue
		}
		displayName := prov.Name
		if displayName == "" {
			displayName = provID
		}
		providers = append(providers, ProviderModelGroup{
			ProviderID:   provID,
			ProviderName: displayName,
			Models:       remaining,
		})
	}

	return GroupedModels{
		Favorites: favorites,
		Providers: providers,
	}
}

// ClampThinking resolves (providerID, modelID) and clamps current downward to the highest supported level.
func (r *ModelRegistry) ClampThinking(providerID, modelID string, current ThinkingLevel) (ThinkingLevel, error) {
	spec, ok := r.Model(providerID, modelID)
	if !ok {
		return "", fmt.Errorf("%w: %s/%s", ErrModelNotFound, providerID, modelID)
	}
	return ClampThinkingLevel(spec, current), nil
}

func resolveFavoriteEntry(providers map[string]ProviderConfig, sortedProvIDs []string, fav string) (CatalogEntry, bool) {
	trimmed := strings.TrimSpace(fav)
	if trimmed == "" {
		return CatalogEntry{}, false
	}
	if provID, modID, hasSlash := strings.Cut(trimmed, "/"); hasSlash {
		if prov, exists := providers[provID]; exists {
			for i := range prov.Models {
				if prov.Models[i].ID == modID {
					return CatalogEntry{
						Ref:        FormatModelRef(provID, modID),
						ProviderID: provID,
						Spec:       prov.Models[i].ToSpec(provID, prov),
					}, true
				}
			}
		}
	}

	for _, provID := range sortedProvIDs {
		prov := providers[provID]
		for i := range prov.Models {
			if prov.Models[i].ID == trimmed {
				return CatalogEntry{
					Ref:        FormatModelRef(provID, prov.Models[i].ID),
					ProviderID: provID,
					Spec:       prov.Models[i].ToSpec(provID, prov),
				}, true
			}
		}
	}
	return CatalogEntry{}, false
}

// MergeModelConfig merges inferred defaults into existing while preserving user overrides
// and strictly locking ThinkingLevelMap whenever existing.ThinkingMapSource == ThinkingMapSourceUser.
func MergeModelConfig(existing, inferred ModelConfig) ModelConfig {
	merged := existing.Clone()

	if merged.DisplayName == "" {
		merged.DisplayName = inferred.DisplayName
	}
	if merged.WireAPI == "" {
		merged.WireAPI = inferred.WireAPI
	}
	if merged.ContextWindow == 0 {
		merged.ContextWindow = inferred.ContextWindow
	}
	if merged.MaxOutput == 0 {
		merged.MaxOutput = inferred.MaxOutput
	}
	if merged.SupportsTools == nil && inferred.SupportsTools != nil {
		merged.SupportsTools = clonePtr(inferred.SupportsTools)
	}
	if len(merged.Inputs) == 0 && len(inferred.Inputs) > 0 {
		merged.Inputs = cloneSlice(inferred.Inputs)
	}
	if merged.Pricing == nil && inferred.Pricing != nil {
		merged.Pricing = inferred.Pricing.Clone()
	}
	if merged.Compat == nil && inferred.Compat != nil {
		merged.Compat = inferred.Compat.Clone()
	}

	if merged.ThinkingMapSource == ThinkingMapSourceUser {
		return merged
	}

	// Preserve explicit manual reasoning/thinking configuration (ThinkingMapSource == "")
	// so re-discovery does not overwrite user-configured reasoning settings.
	manualReasoning := merged.ThinkingMapSource == "" && merged.Reasoning != nil
	manualThinkingMap := merged.ThinkingMapSource == "" && len(merged.ThinkingLevelMap) > 0
	if manualReasoning || manualThinkingMap {
		if merged.Reasoning == nil && inferred.Reasoning != nil {
			merged.Reasoning = clonePtr(inferred.Reasoning)
		}
		reasoningOn := boolValue(merged.Reasoning)
		if len(merged.ThinkingLevelMap) == 0 {
			if reasoningOn {
				if hasActiveThinkingLevel(inferred.ThinkingLevelMap) {
					merged.ThinkingLevelMap = cloneThinkingLevelMap(inferred.ThinkingLevelMap)
				} else {
					merged.ThinkingLevelMap = standardThinkingMap("off", []ThinkingLevel{ThinkingLevelLow, ThinkingLevelMedium, ThinkingLevelHigh})
				}
			} else {
				merged.ThinkingLevelMap = nonReasoningThinkingMap()
			}
		}
		if merged.DefaultThinking == "" {
			if reasoningOn {
				if inferred.DefaultThinking != "" && inferred.DefaultThinking != ThinkingLevelOff {
					merged.DefaultThinking = inferred.DefaultThinking
				} else {
					merged.DefaultThinking = ThinkingLevelMedium
				}
			} else {
				merged.DefaultThinking = ThinkingLevelOff
			}
		}
		merged.DefaultThinking = ClampThinkingLevel(ModelSpec{
			Reasoning:        reasoningOn,
			DefaultThinking:  merged.DefaultThinking,
			ThinkingLevelMap: merged.ThinkingLevelMap,
		}, merged.DefaultThinking)
		return merged
	}

	merged.Reasoning = clonePtr(inferred.Reasoning)
	merged.ThinkingLevelMap = cloneThinkingLevelMap(inferred.ThinkingLevelMap)
	merged.ThinkingMapSource = ThinkingMapSourceAuto
	if merged.DefaultThinking == "" {
		merged.DefaultThinking = inferred.DefaultThinking
	}
	merged.DefaultThinking = ClampThinkingLevel(ModelSpec{
		Reasoning:        boolValue(merged.Reasoning),
		DefaultThinking:  merged.DefaultThinking,
		ThinkingLevelMap: merged.ThinkingLevelMap,
	}, merged.DefaultThinking)
	return merged
}

// MetadataHint supplies optional upstream metadata extracted from GET /models for inference.
type MetadataHint struct {
	ID            string
	DisplayName   string
	ContextWindow int
	MaxOutput     int
	Inputs        []string
	HasReasoning  *bool
	SupportsTools *bool
	Pricing       *Pricing
}

// InferModelConfig builds a ModelConfig with auto-inferred context window, inputs, reasoning capability,
// thinking_level_map, and estimated reference pricing from wireAPI and optional metadata hints.
func InferModelConfig(wireAPI WireAPI, hint MetadataHint) ModelConfig {
	cfg := inferModelDefaultsByID(wireAPI, hint.ID)
	if hint.DisplayName != "" {
		cfg.DisplayName = hint.DisplayName
	}
	if hint.ContextWindow > 0 {
		cfg.ContextWindow = hint.ContextWindow
	}
	if hint.MaxOutput > 0 {
		cfg.MaxOutput = hint.MaxOutput
	}
	if len(hint.Inputs) > 0 {
		cfg.Inputs = cloneSlice(hint.Inputs)
	}
	if hint.SupportsTools != nil {
		cfg.SupportsTools = clonePtr(hint.SupportsTools)
	}
	if hint.Pricing != nil {
		cfg.Pricing = hint.Pricing.Clone()
	}
	if hint.HasReasoning != nil {
		cfg.Reasoning = clonePtr(hint.HasReasoning)
		if boolValue(cfg.Reasoning) && !hasActiveThinkingLevel(cfg.ThinkingLevelMap) {
			cfg.ThinkingLevelMap = standardThinkingMap("off", []ThinkingLevel{ThinkingLevelLow, ThinkingLevelMedium, ThinkingLevelHigh})
			cfg.DefaultThinking = ThinkingLevelMedium
		} else if !boolValue(cfg.Reasoning) {
			cfg.ThinkingLevelMap = nonReasoningThinkingMap()
			cfg.DefaultThinking = ThinkingLevelOff
		}
	}
	cfg.ThinkingMapSource = ThinkingMapSourceAuto
	return cfg
}

func inferModelDefaultsByID(wireAPI WireAPI, modelID string) ModelConfig {
	norm := normalizeModelMatchID(modelID)
	cfg := ModelConfig{
		ID:                modelID,
		ContextWindow:     defaultUnknownContextWindow,
		MaxOutput:         defaultUnknownMaxOutput,
		SupportsTools:     boolPtr(true),
		Inputs:            []string{"text"},
		Reasoning:         boolPtr(false),
		ThinkingMapSource: ThinkingMapSourceAuto,
	}

	switch {
	case strings.Contains(norm, "claude"):
		applyClaudeDefaults(&cfg, norm)
	case strings.Contains(norm, "gemini"):
		applyGeminiDefaults(&cfg, norm)
	case strings.Contains(norm, "gpt-5"):
		applyGPT5Defaults(&cfg, norm)
	case strings.Contains(norm, "gpt-4"):
		cfg.ContextWindow = 128000
		cfg.MaxOutput = 16384
		if strings.Contains(norm, "gpt-4.1") {
			cfg.ContextWindow = 1047576
			cfg.MaxOutput = 32768
		}
		cfg.Inputs = []string{"text", "image"}
		cfg.Pricing = estimatedPricing(2.0, 0.5, 0, 8.0, nil)
	case isOpenAIReasoningID(norm):
		cfg.ContextWindow = 200000
		cfg.MaxOutput = 100000
		cfg.Inputs = []string{"text", "image"}
		cfg.Reasoning = boolPtr(true)
		cfg.DefaultThinking = ThinkingLevelMedium
		cfg.ThinkingLevelMap = standardThinkingMap("off", []ThinkingLevel{ThinkingLevelLow, ThinkingLevelMedium, ThinkingLevelHigh})
		cfg.Pricing = estimatedPricing(1.1, 0.275, 0, 4.4, nil)
	case isGenericReasoningID(norm):
		cfg.ContextWindow = 131072
		cfg.MaxOutput = 32768
		cfg.Reasoning = boolPtr(true)
		cfg.DefaultThinking = ThinkingLevelMedium
		cfg.ThinkingLevelMap = standardThinkingMap("off", []ThinkingLevel{ThinkingLevelLow, ThinkingLevelMedium, ThinkingLevelHigh})
		cfg.Pricing = estimatedPricing(0.55, 0.14, 0, 2.19, nil)
	case strings.Contains(norm, "deepseek"):
		cfg.ContextWindow = 131072
		cfg.MaxOutput = 8192
		cfg.Pricing = estimatedPricing(0.27, 0.07, 0, 1.1, nil)
	}

	if !boolValue(cfg.Reasoning) {
		cfg.DefaultThinking = ThinkingLevelOff
		cfg.ThinkingLevelMap = nonReasoningThinkingMap()
	}
	if wireAPI == WireAPIGoogleGemini && !strings.Contains(norm, "gemini") && len(cfg.Inputs) == 1 {
		cfg.Inputs = []string{"text", "image"}
	}
	return cfg
}

func applyClaudeDefaults(cfg *ModelConfig, norm string) {
	cfg.ContextWindow = 200000
	cfg.Inputs = []string{"text", "image"}
	is35 := strings.Contains(norm, "3-5") || strings.Contains(norm, "3.5") || strings.Contains(norm, "claude-3-")
	if is35 && !strings.Contains(norm, "3-7") && !strings.Contains(norm, "3.7") {
		cfg.MaxOutput = 8192
		cfg.Pricing = estimatedPricing(3.0, 0.3, 3.75, 15.0, nil)
		return
	}
	cfg.MaxOutput = 64000
	cfg.Reasoning = boolPtr(true)
	cfg.DefaultThinking = ThinkingLevelMedium
	levels := []ThinkingLevel{ThinkingLevelLow, ThinkingLevelMedium, ThinkingLevelHigh}
	switch {
	case strings.Contains(norm, "opus-4-6") || strings.Contains(norm, "opus-4.6") || strings.Contains(norm, "4-6-opus"):
		levels = append(levels, ThinkingLevelMax)
		cfg.Pricing = estimatedPricing(5.0, 0.5, 6.25, 25.0, nil)
	case strings.Contains(norm, "opus"):
		cfg.Pricing = estimatedPricing(15.0, 1.5, 18.75, 75.0, nil)
	case strings.Contains(norm, "haiku"):
		cfg.Pricing = estimatedPricing(1.0, 0.1, 1.25, 5.0, nil)
	default:
		cfg.Pricing = estimatedPricing(3.0, 0.3, 3.75, 15.0, nil)
	}
	cfg.ThinkingLevelMap = standardThinkingMap("off", levels)
}

func applyGeminiDefaults(cfg *ModelConfig, norm string) {
	cfg.ContextWindow = 1048576
	cfg.Inputs = []string{"text", "image"}
	if strings.Contains(norm, "2.0") || strings.Contains(norm, "2-0") || strings.Contains(norm, "1.5") || strings.Contains(norm, "1-5") {
		cfg.MaxOutput = 8192
		cfg.Pricing = estimatedPricing(0.10, 0.025, 0, 0.40, nil)
		return
	}
	cfg.MaxOutput = 65536
	cfg.Reasoning = boolPtr(true)
	cfg.DefaultThinking = ThinkingLevelMedium
	levels := []ThinkingLevel{ThinkingLevelLow, ThinkingLevelMedium, ThinkingLevelHigh}
	switch {
	case strings.Contains(norm, "gemini-4"):
		if !strings.Contains(norm, "carbon") && !strings.Contains(norm, "argon") && !strings.Contains(norm, "flash") && !strings.Contains(norm, "lite") {
			levels = append(levels, ThinkingLevelXHigh)
			cfg.DefaultThinking = ThinkingLevelHigh
		}
		cfg.ThinkingLevelMap = standardThinkingMap("", levels)
	case strings.Contains(norm, "gemini-3") || strings.Contains(norm, "deep-think"):
		levels = append(levels, ThinkingLevelUltra)
		cfg.ThinkingLevelMap = standardThinkingMap("off", levels)
	default:
		cfg.ThinkingLevelMap = standardThinkingMap("off", levels)
	}
	if strings.Contains(norm, "flash") {
		cfg.Pricing = estimatedPricing(0.30, 0.075, 0, 2.50, nil)
	} else {
		cfg.Pricing = estimatedPricing(1.25, 0.31, 0, 10.0, nil)
	}
}

func applyGPT5Defaults(cfg *ModelConfig, norm string) {
	cfg.ContextWindow = 400000
	cfg.MaxOutput = 128000
	cfg.Inputs = []string{"text", "image"}
	cfg.Reasoning = boolPtr(true)
	cfg.DefaultThinking = ThinkingLevelMedium
	levels := []ThinkingLevel{ThinkingLevelLow, ThinkingLevelMedium, ThinkingLevelHigh}
	if strings.Contains(norm, "codex") || strings.Contains(norm, "5.2") || strings.Contains(norm, "5.3") || strings.Contains(norm, "5.4") || strings.Contains(norm, "5.6") {
		levels = append(levels, ThinkingLevelXHigh)
	}
	cfg.ThinkingLevelMap = standardThinkingMap("none", levels)
	if strings.Contains(norm, "mini") || strings.Contains(norm, "nano") {
		cfg.Pricing = estimatedPricing(0.25, 0.025, 0, 2.0, nil)
	} else {
		cfg.Pricing = estimatedPricing(1.25, 0.125, 0, 10.0, nil)
	}
}

func normalizeModelMatchID(id string) string {
	lower := strings.ToLower(strings.TrimSpace(id))
	if _, after, ok := strings.Cut(lower, "/"); ok {
		return after
	}
	return lower
}

func isOpenAIReasoningID(norm string) bool {
	return strings.HasPrefix(norm, "o1") || strings.HasPrefix(norm, "o3") || strings.HasPrefix(norm, "o4")
}

func isGenericReasoningID(norm string) bool {
	return strings.Contains(norm, "reasoner") ||
		strings.Contains(norm, "-r1") ||
		strings.HasPrefix(norm, "r1") ||
		strings.Contains(norm, "thinking") ||
		strings.Contains(norm, "qwq")
}

func standardThinkingMap(offParam string, enabled []ThinkingLevel) map[ThinkingLevel]*string {
	m := make(map[ThinkingLevel]*string, len(thinkingOrder))
	enabledSet := make(map[ThinkingLevel]struct{}, len(enabled))
	for _, lvl := range enabled {
		enabledSet[lvl] = struct{}{}
	}
	for _, lvl := range thinkingOrder {
		if lvl == ThinkingLevelOff {
			if strings.TrimSpace(offParam) != "" {
				v := offParam
				m[lvl] = &v
			} else {
				m[lvl] = nil
			}
			continue
		}
		if _, ok := enabledSet[lvl]; ok {
			v := string(lvl)
			m[lvl] = &v
		} else {
			m[lvl] = nil
		}
	}
	return m
}

func nonReasoningThinkingMap() map[ThinkingLevel]*string {
	return standardThinkingMap("off", nil)
}

func hasActiveThinkingLevel(m map[ThinkingLevel]*string) bool {
	for lvl, ptr := range m {
		if lvl != ThinkingLevelOff && ptr != nil && strings.TrimSpace(*ptr) != "" {
			return true
		}
	}
	return false
}

func estimatedPricing(in, cacheRead, cacheWrite, out float64, reasoning *float64) *Pricing {
	return &Pricing{
		Source:             PricingSourceEstimated,
		InputUncachedPer1M: &in,
		CacheReadPer1M:     &cacheRead,
		CacheWritePer1M:    &cacheWrite,
		OutputPer1M:        &out,
		ReasoningPer1M:     clonePtr(reasoning),
	}
}

func readAndValidateModelsFile(path string) (ModelsConfig, error) {
	raw, err := readConfigFile(path, false)
	if err != nil {
		return ModelsConfig{}, err
	}
	var cfg ModelsConfig
	if err := unmarshalJSONObject(raw, &cfg); err != nil {
		return ModelsConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Version == 0 {
		cfg.Version = CurrentModelsConfigVersion
	}
	if cfg.Favorites == nil {
		cfg.Favorites = []string{}
	}
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]ProviderConfig)
	}
	for id, prov := range cfg.Providers {
		if prov.Models == nil {
			prov.Models = []ModelConfig{}
			cfg.Providers[id] = prov
		}
	}
	if err := cfg.Validate(); err != nil {
		return ModelsConfig{}, err
	}
	return cfg, nil
}

func validateProviderID(id string) error {
	if id == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/ \t\r\n") || strings.ContainsFunc(id, unicode.IsControl) {
		return fmt.Errorf("%w: invalid provider id %q", ErrInvalidModelConfig, id)
	}
	return nil
}

func validateCompatConfig(c *CompatConfig) error {
	if c == nil {
		return nil
	}
	for k, v := range c.Headers {
		if !isValidHTTPHeaderName(k) || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%w: invalid compat header %q", ErrInvalidModelConfig, k)
		}
	}
	return nil
}

func validateHTTPBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("malformed http(s) URL")
	}
	if u.User != nil {
		return errors.New("base_url must not contain userinfo credentials")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("expected http(s) URL with host")
	}
	return nil
}

func validatePricing(p *Pricing) error {
	if p.Source != "" && !p.Source.IsValid() {
		return fmt.Errorf("%w: invalid pricing source %q", ErrInvalidModelConfig, p.Source)
	}
	rates := []*float64{
		p.InputUncachedPer1M,
		p.CacheReadPer1M,
		p.CacheWritePer1M,
		p.OutputPer1M,
		p.ReasoningPer1M,
	}
	for _, r := range rates {
		if r == nil {
			continue
		}
		if math.IsNaN(*r) || math.IsInf(*r, 0) {
			return fmt.Errorf("%w: non-finite pricing rate %v", ErrInvalidModelConfig, *r)
		}
		if *r < 0 {
			return fmt.Errorf("%w: negative pricing rate %v", ErrInvalidModelConfig, *r)
		}
	}
	return nil
}

func boolPtr(v bool) *bool {
	return &v
}

func boolValue(p *bool) bool {
	return p != nil && *p
}

func mergeCompatConfig(base, override *CompatConfig) *CompatConfig {
	if base == nil {
		return override.Clone()
	}
	if override == nil {
		return base.Clone()
	}
	cp := base.Clone()
	if override.SupportsStore != nil {
		cp.SupportsStore = clonePtr(override.SupportsStore)
	}
	if override.SupportsDeveloperRole != nil {
		cp.SupportsDeveloperRole = clonePtr(override.SupportsDeveloperRole)
	}
	if override.SupportsUsageInStreaming != nil {
		cp.SupportsUsageInStreaming = clonePtr(override.SupportsUsageInStreaming)
	}
	if override.SupportsReasoningEffort != nil {
		cp.SupportsReasoningEffort = clonePtr(override.SupportsReasoningEffort)
	}
	if override.MaxTokensField != "" {
		cp.MaxTokensField = override.MaxTokensField
	}
	if override.ReasoningEffortField != "" {
		cp.ReasoningEffortField = override.ReasoningEffortField
	}
	if override.ThinkingFormat != "" {
		cp.ThinkingFormat = override.ThinkingFormat
	}
	if len(override.Headers) > 0 {
		if cp.Headers == nil {
			cp.Headers = make(map[string]string, len(override.Headers))
		}
		for k, v := range override.Headers {
			cp.Headers[k] = v
		}
	}
	return cp
}

func sortedProviderIDs(providers map[string]ProviderConfig) []string {
	ids := make([]string, 0, len(providers))
	for id := range providers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
