package model

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// Pricing defines per-million-token rates in USD across the 5 mutually exclusive usage buckets.
// Nil rates distinguish missing pricing from explicit zero cost; when ReasoningPer1M is nil,
// cost calculation falls back to OutputPer1M.
type Pricing struct {
	Source             PricingSource `json:"source"`
	InputUncachedPer1M *float64      `json:"input_uncached_per_1m,omitempty"`
	CacheReadPer1M     *float64      `json:"cache_read_per_1m,omitempty"`
	CacheWritePer1M    *float64      `json:"cache_write_per_1m,omitempty"`
	OutputPer1M        *float64      `json:"output_per_1m,omitempty"`
	ReasoningPer1M     *float64      `json:"reasoning_per_1m,omitempty"`
}

// Clone returns a deep copy of p, or nil if p is nil.
func (p *Pricing) Clone() *Pricing {
	if p == nil {
		return nil
	}
	cp := *p
	cp.InputUncachedPer1M = clonePtr(p.InputUncachedPer1M)
	cp.CacheReadPer1M = clonePtr(p.CacheReadPer1M)
	cp.CacheWritePer1M = clonePtr(p.CacheWritePer1M)
	cp.OutputPer1M = clonePtr(p.OutputPer1M)
	cp.ReasoningPer1M = clonePtr(p.ReasoningPer1M)
	return &cp
}

// CompatConfig describes optional relay compatibility overrides for OpenAI-compatible endpoints.
type CompatConfig struct {
	SupportsStore            *bool             `json:"supports_store,omitempty"`
	SupportsDeveloperRole    *bool             `json:"supports_developer_role,omitempty"`
	SupportsUsageInStreaming *bool             `json:"supports_usage_in_streaming,omitempty"`
	SupportsReasoningEffort  *bool             `json:"supports_reasoning_effort,omitempty"`
	MaxTokensField           string            `json:"max_tokens_field,omitempty"`
	ReasoningEffortField     string            `json:"reasoning_effort_field,omitempty"`
	ThinkingFormat           string            `json:"thinking_format,omitempty"`
	Headers                  map[string]string `json:"headers,omitempty"`
}

// Clone returns a deep copy of c, or nil if c is nil.
func (c *CompatConfig) Clone() *CompatConfig {
	if c == nil {
		return nil
	}
	cp := *c
	cp.SupportsStore = clonePtr(c.SupportsStore)
	cp.SupportsDeveloperRole = clonePtr(c.SupportsDeveloperRole)
	cp.SupportsUsageInStreaming = clonePtr(c.SupportsUsageInStreaming)
	cp.SupportsReasoningEffort = clonePtr(c.SupportsReasoningEffort)
	cp.Headers = cloneMap(c.Headers)
	return &cp
}

// ModelSpec identifies a concrete target model, wire protocol, and capability metadata.
//
//nolint:revive // ModelSpec is the canonical IR type name specified in Issues #20 and #22.
type ModelSpec struct {
	Provider          string                    `json:"provider"`
	Model             string                    `json:"model"`
	WireAPI           WireAPI                   `json:"wire_api"`
	BaseURL           string                    `json:"base_url,omitempty"`
	DisplayName       string                    `json:"display_name,omitempty"`
	ContextWindow     int                       `json:"context_window,omitempty"`
	MaxOutput         int                       `json:"max_output,omitempty"`
	SupportsTools     bool                      `json:"supports_tools,omitempty"`
	Inputs            []string                  `json:"inputs,omitempty"`
	Reasoning         bool                      `json:"reasoning,omitempty"`
	DefaultThinking   ThinkingLevel             `json:"default_thinking,omitempty"`
	ThinkingLevelMap  map[ThinkingLevel]*string `json:"thinking_level_map,omitempty"`
	ThinkingMapSource ThinkingMapSource         `json:"thinking_map_source,omitempty"`
	Pricing           *Pricing                  `json:"pricing,omitempty"`
	Compat            *CompatConfig             `json:"compat,omitempty"`
}

// Clone returns a deep copy of s.
func (s ModelSpec) Clone() ModelSpec {
	cp := s
	cp.Inputs = cloneSlice(s.Inputs)
	cp.ThinkingLevelMap = cloneThinkingLevelMap(s.ThinkingLevelMap)
	cp.Pricing = s.Pricing.Clone()
	cp.Compat = s.Compat.Clone()
	return cp
}

// SupportsImageInput reports whether s accepts image inputs.
// An empty Inputs slice defaults to true to preserve compatibility with minimal test stubs.
func (s ModelSpec) SupportsImageInput() bool {
	if len(s.Inputs) == 0 {
		return true
	}
	for _, in := range s.Inputs {
		if strings.EqualFold(strings.TrimSpace(in), "image") {
			return true
		}
	}
	return false
}

func cloneThinkingLevelMap(src map[ThinkingLevel]*string) map[ThinkingLevel]*string {
	if src == nil {
		return nil
	}
	dst := make(map[ThinkingLevel]*string, len(src))
	for k, v := range src {
		dst[k] = clonePtr(v)
	}
	return dst
}

// ToolDefinition declares a tool schema exposed to an LLM provider.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Clone returns a deep copy of d with an independent Parameters byte buffer.
func (d ToolDefinition) Clone() ToolDefinition {
	cp := d
	cp.Parameters = cloneBytes(d.Parameters)
	return cp
}

// GenerateRequest carries a provider-agnostic completion request in Canonical IR.
type GenerateRequest struct {
	Model         ModelSpec         `json:"model"`
	System        string            `json:"system,omitempty"`
	Messages      []Message         `json:"messages"`
	Tools         []ToolDefinition  `json:"tools,omitempty"`
	ThinkingLevel ThinkingLevel     `json:"thinking_level,omitempty"`
	MaxTokens     int               `json:"max_tokens,omitempty"`
	Temperature   *float64          `json:"temperature,omitempty"`
	StopSequences []string          `json:"stop_sequences,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// Clone returns a deep copy of r, or nil if r is nil.
func (r *GenerateRequest) Clone() *GenerateRequest {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Model = r.Model.Clone()
	cp.Messages = CloneMessages(r.Messages)
	if r.Tools != nil {
		cp.Tools = make([]ToolDefinition, len(r.Tools))
		for i := range r.Tools {
			cp.Tools[i] = r.Tools[i].Clone()
		}
	}
	cp.Temperature = clonePtr(r.Temperature)
	cp.StopSequences = cloneSlice(r.StopSequences)
	cp.Metadata = cloneMap(r.Metadata)
	return &cp
}

// StreamEvent represents a single incremental or terminal event emitted by Provider.Stream.
// For StreamEventError, Err may carry a structured in-process error (e.g. *ProviderError)
// for retry and classification decisions without being serialized to JSON.
type StreamEvent struct {
	Type             StreamEventType `json:"type"`
	Delta            string          `json:"delta,omitempty"`
	Signature        string          `json:"signature,omitempty"`
	RedactedData     string          `json:"redacted_data,omitempty"`
	ToolUseID        string          `json:"tool_use_id,omitempty"`
	ToolName         string          `json:"tool_name,omitempty"`
	ToolInput        json.RawMessage `json:"tool_input,omitempty"`
	ThoughtSignature string          `json:"thought_signature,omitempty"`
	Usage            *Usage          `json:"usage,omitempty"`
	StopReason       StopReason      `json:"stop_reason,omitempty"`
	Error            string          `json:"error,omitempty"`
	Err              error           `json:"-"`
}

// Clone returns a deep copy of e with independent ToolInput and Usage data.
func (e StreamEvent) Clone() StreamEvent {
	cp := e
	cp.ToolInput = cloneBytes(e.ToolInput)
	cp.Usage = e.Usage.Clone()
	return cp
}

// Provider streams completions for a GenerateRequest using Canonical IR events.
type Provider interface {
	Name() string
	Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error)
}

// AuthProvider applies and refreshes credentials for outbound provider HTTP requests.
type AuthProvider interface {
	Type() string
	Apply(ctx context.Context, req *http.Request) error
	Refresh(ctx context.Context) error
}
