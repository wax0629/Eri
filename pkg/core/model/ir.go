package model

import "encoding/json"

// Media holds an inline or remote media payload reserved for multimodal content blocks.
type Media struct {
	MIME string `json:"mime,omitempty"`
	URL  string `json:"url,omitempty"`
	Data []byte `json:"data,omitempty"`
}

// Clone returns a deep copy of m, or nil if m is nil.
func (m *Media) Clone() *Media {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Data = cloneBytes(m.Data)
	return &cp
}

// ContentBlock represents a single typed element inside a Canonical IR Message.
type ContentBlock struct {
	Type             BlockType       `json:"type"`
	Text             string          `json:"text,omitempty"`
	Signature        string          `json:"signature,omitempty"`
	RedactedData     string          `json:"redacted_data,omitempty"`
	ToolUseID        string          `json:"tool_use_id,omitempty"`
	ToolName         string          `json:"tool_name,omitempty"`
	ToolInput        json.RawMessage `json:"tool_input,omitempty"`
	ThoughtSignature string          `json:"thought_signature,omitempty"`
	ToolOutput       string          `json:"tool_output,omitempty"`
	IsError          bool            `json:"is_error,omitempty"`
	Media            *Media          `json:"media,omitempty"`
}

// Clone returns a deep copy of b with independent ToolInput and Media buffers.
func (b ContentBlock) Clone() ContentBlock {
	cp := b
	cp.ToolInput = cloneBytes(b.ToolInput)
	cp.Media = b.Media.Clone()
	return cp
}

// Usage captures Eri's 5 mutually exclusive token accounting buckets.
// UncachedInputTokens, CacheReadTokens, and CacheWriteTokens sum to total input tokens;
// OutputTokens and ReasoningTokens sum to total output tokens.
type Usage struct {
	UncachedInputTokens int64 `json:"uncached_input_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheWriteTokens    int64 `json:"cache_write_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	ReasoningTokens     int64 `json:"reasoning_tokens"`
	HasCacheBreakdown   bool  `json:"has_cache_breakdown"`
}

// Clone returns a deep copy of u, or nil if u is nil.
func (u *Usage) Clone() *Usage {
	return clonePtr(u)
}

// Message is the immutable Canonical IR unit exchanged across providers and stored in history.
// Provenance and result fields (Provider through Usage) are populated only for assistant messages.
type Message struct {
	Role    Role           `json:"role"`
	Content []ContentBlock `json:"content"`

	Provider      string        `json:"provider,omitempty"`
	WireAPI       WireAPI       `json:"wire_api,omitempty"`
	Model         string        `json:"model,omitempty"`
	ThinkingLevel ThinkingLevel `json:"thinking_level,omitempty"`
	StopReason    StopReason    `json:"stop_reason,omitempty"`
	ErrorMessage  string        `json:"error_message,omitempty"`
	Usage         *Usage        `json:"usage,omitempty"`
}

// Clone returns a deep copy of m so downstream transformations never mutate persisted history.
func (m Message) Clone() Message {
	cp := m
	if m.Content != nil {
		cp.Content = make([]ContentBlock, len(m.Content))
		for i := range m.Content {
			cp.Content[i] = m.Content[i].Clone()
		}
	}
	cp.Usage = m.Usage.Clone()
	return cp
}

// CloneMessages returns a deep copy of msgs, preserving nil vs non-nil empty slices.
func CloneMessages(msgs []Message) []Message {
	if msgs == nil {
		return nil
	}
	cp := make([]Message, len(msgs))
	for i := range msgs {
		cp[i] = msgs[i].Clone()
	}
	return cp
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneBytes(src []byte) []byte {
	if src == nil {
		return nil
	}
	dst := make([]byte, len(src))
	copy(dst, src)
	return dst
}

func cloneSlice[T any](src []T) []T {
	if src == nil {
		return nil
	}
	dst := make([]T, len(src))
	copy(dst, src)
	return dst
}

func cloneMap[K comparable, V any](src map[K]V) map[K]V {
	if src == nil {
		return nil
	}
	dst := make(map[K]V, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
