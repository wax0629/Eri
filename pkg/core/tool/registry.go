package tool

import (
	"cmp"
	"fmt"
	"slices"
	"sync"

	"github.com/wax0629/eri/pkg/core/model"
)

type registeredTool struct {
	tool Tool
	def  Definition
}

// Registry stores validated stateless Tools and produces byte-stable,
// lexicographically sorted declarations safe for concurrent access.
type Registry struct {
	mu     sync.RWMutex
	byName map[string]registeredTool
	sorted []Definition
}

// NewRegistry returns an empty initialized Registry.
func NewRegistry() *Registry {
	return &Registry{byName: make(map[string]registeredTool)}
}

// Register atomically validates and registers one or more tools.
// Invalid tools or duplicate names (existing or within the batch) leave r unchanged.
func (r *Registry) Register(tools ...Tool) error {
	if len(tools) == 0 {
		return nil
	}
	staged := make([]registeredTool, 0, len(tools))
	seenBatch := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		def, err := DefinitionOf(t)
		if err != nil {
			return err
		}
		if _, dup := seenBatch[def.Name]; dup {
			return fmt.Errorf("%w: %q", ErrDuplicateTool, def.Name)
		}
		seenBatch[def.Name] = struct{}{}
		staged = append(staged, registeredTool{tool: t, def: def})
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byName == nil {
		r.byName = make(map[string]registeredTool, len(staged))
	}
	for _, item := range staged {
		if _, exists := r.byName[item.def.Name]; exists {
			return fmt.Errorf("%w: %q", ErrDuplicateTool, item.def.Name)
		}
	}
	for _, item := range staged {
		r.byName[item.def.Name] = item
	}
	sorted := make([]Definition, 0, len(r.byName))
	for _, item := range r.byName {
		sorted = append(sorted, item.def)
	}
	slices.SortFunc(sorted, func(a, b Definition) int { return cmp.Compare(a.Name, b.Name) })
	r.sorted = sorted
	return nil
}

// Get returns the registered Tool for name, or false if absent.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	item, ok := r.byName[name]
	return item.tool, ok
}

// Definition returns a deep-cloned Definition for name, or false if absent.
func (r *Registry) Definition(name string) (Definition, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	item, ok := r.byName[name]
	if !ok {
		return Definition{}, false
	}
	return item.def.Clone(), true
}

// Len returns the number of registered tools.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.sorted)
}

// Names returns all registered tool names in lexicographical order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, len(r.sorted))
	for i := range r.sorted {
		names[i] = r.sorted[i].Name
	}
	return names
}

// Definitions returns deep-cloned Definitions sorted lexicographically by tool name.
func (r *Registry) Definitions() []Definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Definition, len(r.sorted))
	for i := range r.sorted {
		out[i] = r.sorted[i].Clone()
	}
	return out
}

// ModelDefinitions returns deep-cloned model.ToolDefinitions sorted lexicographically
// by tool name for byte-stable Layer 1 declarations.
func (r *Registry) ModelDefinitions() []model.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return ToModelDefinitions(r.sorted)
}

// Filter returns deep-cloned Definitions allowed by profile and optional filters,
// sorted lexicographically by tool name.
func (r *Registry) Filter(profile ToolProfile, opts ...FilterOption) ([]Definition, error) {
	r.mu.RLock()
	snapshot := slices.Clone(r.sorted)
	r.mu.RUnlock()
	return FilterDefinitions(snapshot, profile, opts...)
}

// FilterModelDefinitions returns deep-cloned model.ToolDefinitions allowed by profile
// and optional filters, sorted lexicographically by tool name.
func (r *Registry) FilterModelDefinitions(profile ToolProfile, opts ...FilterOption) ([]model.ToolDefinition, error) {
	defs, err := r.Filter(profile, opts...)
	if err != nil {
		return nil, err
	}
	return ToModelDefinitions(defs), nil
}
