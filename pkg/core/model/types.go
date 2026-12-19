package model

// Role identifies the speaker or source of a message in the Canonical IR.
type Role string

const (
	// RoleUser represents an end-user or injected control prompt message.
	RoleUser Role = "user"
	// RoleAssistant represents a model-generated response message.
	RoleAssistant Role = "assistant"
	// RoleToolResult represents tool execution output returned to the model.
	RoleToolResult Role = "tool_result"
)

// IsValid reports whether r is a supported Canonical IR message role.
func (r Role) IsValid() bool {
	switch r {
	case RoleUser, RoleAssistant, RoleToolResult:
		return true
	default:
		return false
	}
}

// BlockType identifies the kind of payload stored inside a ContentBlock.
type BlockType string

const (
	// BlockTypeText holds plain text content.
	BlockTypeText BlockType = "text"
	// BlockTypeThinking holds model reasoning text and optional vendor signatures.
	BlockTypeThinking BlockType = "thinking"
	// BlockTypeRedactedThinking holds opaque encrypted reasoning payload that must be echoed verbatim.
	BlockTypeRedactedThinking BlockType = "redacted_thinking"
	// BlockTypeToolUse holds a model-requested tool invocation.
	BlockTypeToolUse BlockType = "tool_use"
	// BlockTypeToolResult holds the output of an executed tool invocation.
	BlockTypeToolResult BlockType = "tool_result"
	// BlockTypeMedia holds a reserved multimodal media reference.
	BlockTypeMedia BlockType = "media"
)

// IsValid reports whether t is a supported ContentBlock type.
func (t BlockType) IsValid() bool {
	switch t {
	case BlockTypeText, BlockTypeThinking, BlockTypeRedactedThinking, BlockTypeToolUse, BlockTypeToolResult, BlockTypeMedia:
		return true
	default:
		return false
	}
}

// StopReason identifies why a model generation turn ended.
type StopReason string

const (
	// StopReasonStop indicates natural completion without pending tool calls.
	StopReasonStop StopReason = "stop"
	// StopReasonToolUse indicates the model stopped to invoke one or more tools.
	StopReasonToolUse StopReason = "toolUse"
	// StopReasonLength indicates output was truncated by max tokens / context limit.
	StopReasonLength StopReason = "length"
	// StopReasonAborted indicates generation was canceled by the caller or user.
	StopReasonAborted StopReason = "aborted"
	// StopReasonError indicates generation failed due to an upstream or transport error.
	StopReasonError StopReason = "error"
)

// IsValid reports whether s is a supported terminal StopReason.
func (s StopReason) IsValid() bool {
	switch s {
	case StopReasonStop, StopReasonToolUse, StopReasonLength, StopReasonAborted, StopReasonError:
		return true
	default:
		return false
	}
}

// WireAPI identifies the wire protocol spoken by a model provider endpoint.
type WireAPI string

const (
	// WireAPIOpenAICompletions uses the OpenAI Chat Completions SSE protocol.
	WireAPIOpenAICompletions WireAPI = "openai-completions"
	// WireAPIAnthropicMessages uses the Anthropic Messages SSE protocol.
	WireAPIAnthropicMessages WireAPI = "anthropic-messages"
	// WireAPIGoogleGemini uses the Google Gemini generateContent streaming protocol.
	WireAPIGoogleGemini WireAPI = "google-gemini"
	// WireAPIOpenAIResponses uses the OpenAI Responses SSE protocol.
	WireAPIOpenAIResponses WireAPI = "openai-responses"
)

// IsValid reports whether w is a known WireAPI protocol identifier.
func (w WireAPI) IsValid() bool {
	switch w {
	case WireAPIOpenAICompletions, WireAPIAnthropicMessages, WireAPIGoogleGemini, WireAPIOpenAIResponses:
		return true
	default:
		return false
	}
}

// PricingSource indicates how a model's token pricing rates were obtained.
type PricingSource string

const (
	// PricingSourceConfigured indicates user- or registry-configured exact rates.
	PricingSourceConfigured PricingSource = "configured"
	// PricingSourceEstimated indicates reference/fallback estimated rates.
	PricingSourceEstimated PricingSource = "estimated"
)

// IsValid reports whether s is a supported PricingSource.
func (s PricingSource) IsValid() bool {
	switch s {
	case PricingSourceConfigured, PricingSourceEstimated:
		return true
	default:
		return false
	}
}

// CostStatus indicates the confidence level of a computed USD cost.
type CostStatus string

const (
	// CostStatusExact indicates cost was computed from configured pricing rates.
	CostStatusExact CostStatus = "exact"
	// CostStatusEstimated indicates cost used at least one reference/estimated pricing rate.
	CostStatusEstimated CostStatus = "estimated"
	// CostStatusUnknown indicates cost could not be determined (missing usage or required rate).
	CostStatusUnknown CostStatus = "unknown"
)

// IsValid reports whether s is a supported CostStatus.
func (s CostStatus) IsValid() bool {
	switch s {
	case CostStatusExact, CostStatusEstimated, CostStatusUnknown:
		return true
	default:
		return false
	}
}

// UsagePurpose classifies why a model call was made for cost and cache aggregation.
type UsagePurpose string

const (
	// MetadataKeyPurpose is the conventional GenerateRequest.Metadata key carrying a UsagePurpose value.
	MetadataKeyPurpose = "purpose"
	// MetadataKeySessionID is the conventional GenerateRequest.Metadata key carrying the session ID.
	MetadataKeySessionID = "session_id"
	// MetadataKeyRunID is the conventional GenerateRequest.Metadata key carrying the run ID.
	MetadataKeyRunID = "run_id"
	// MetadataKeyStepNo is the conventional GenerateRequest.Metadata key carrying the 1-based step number.
	MetadataKeyStepNo = "step_no"
	// MetadataKeyLayerMap is the conventional GenerateRequest.Metadata key carrying a JSON array of
	// MessageLayerSpan entries describing the 4-layer attribution (Layer 2 / 3 / 4) and content-block
	// counts of GenerateRequest.Messages for wire observers (never transmitted to LLM endpoints).
	MetadataKeyLayerMap = "layer_map"
	// MetadataKeyTransport is the conventional WireRequestEvent.Metadata key identifying
	// non-HTTP synthetic transports (such as "replay" for ReplayProvider).
	MetadataKeyTransport = "transport"

	// UsagePurposeMain marks primary agent-loop inference calls included in main cache hit rate.
	UsagePurposeMain UsagePurpose = "main"
	// UsagePurposeCompaction marks context-compaction summary calls counted in total cost
	// but excluded from main-loop cache hit rate.
	UsagePurposeCompaction UsagePurpose = "compaction"
)

// MessageLayerSpan records the 4-layer prompt origin (2, 3, or 4) and content-block count of a
// single Canonical IR message in GenerateRequest.Messages. Downstream wire observers can combine
// this ordered span list with provider message-merging rules (such as Anthropic adjacent-role
// concatenation) to recover exact content-block layer attribution.
type MessageLayerSpan struct {
	Index      int  `json:"index"`
	Layer      int  `json:"layer"`
	Role       Role `json:"role"`
	BlockCount int  `json:"blocks"`
}

// IsValid reports whether p is a supported UsagePurpose.
func (p UsagePurpose) IsValid() bool {
	switch p {
	case UsagePurposeMain, UsagePurposeCompaction:
		return true
	default:
		return false
	}
}

// ThinkingLevel controls reasoning budget / effort requested from capable models.
type ThinkingLevel string

const (
	// ThinkingLevelOff disables extended reasoning output.
	ThinkingLevelOff ThinkingLevel = "off"
	// ThinkingLevelLow requests low reasoning effort.
	ThinkingLevelLow ThinkingLevel = "low"
	// ThinkingLevelMedium requests balanced reasoning effort.
	ThinkingLevelMedium ThinkingLevel = "medium"
	// ThinkingLevelHigh requests high reasoning effort.
	ThinkingLevelHigh ThinkingLevel = "high"
	// ThinkingLevelXHigh requests extra-high reasoning effort.
	ThinkingLevelXHigh ThinkingLevel = "xhigh"
	// ThinkingLevelMax requests maximum model-supported reasoning effort.
	ThinkingLevelMax ThinkingLevel = "max"
	// ThinkingLevelUltra requests ultra reasoning effort on models supporting extended tiers.
	ThinkingLevelUltra ThinkingLevel = "ultra"
)

// IsValid reports whether l is a supported ThinkingLevel value.
func (l ThinkingLevel) IsValid() bool {
	switch l {
	case ThinkingLevelOff,
		ThinkingLevelLow,
		ThinkingLevelMedium,
		ThinkingLevelHigh,
		ThinkingLevelXHigh,
		ThinkingLevelMax,
		ThinkingLevelUltra:
		return true
	default:
		return false
	}
}

// ThinkingMapSource tracks whether a model's ThinkingLevelMap came from automatic inference
// or explicit user customization (which must not be overwritten by subsequent auto-inference).
type ThinkingMapSource string

const (
	// ThinkingMapSourceAuto indicates an automatically inferred ThinkingLevelMap.
	ThinkingMapSourceAuto ThinkingMapSource = "auto"
	// ThinkingMapSourceUser indicates a user-edited ThinkingLevelMap.
	ThinkingMapSourceUser ThinkingMapSource = "user"
)

// IsValid reports whether s is a supported ThinkingMapSource.
func (s ThinkingMapSource) IsValid() bool {
	switch s {
	case ThinkingMapSourceAuto, ThinkingMapSourceUser:
		return true
	default:
		return false
	}
}

// AuthType identifies the credential mechanism stored in auth.json.
type AuthType string

const (
	// AuthTypeAPIKey sends credentials in a dedicated API key header (e.g. x-api-key, x-goog-api-key).
	AuthTypeAPIKey AuthType = "api_key"
	// AuthTypeBearer sends credentials as an Authorization: Bearer <token> header.
	AuthTypeBearer AuthType = "bearer"
)

// IsValid reports whether t is a supported AuthType.
func (t AuthType) IsValid() bool {
	switch t {
	case AuthTypeAPIKey, AuthTypeBearer:
		return true
	default:
		return false
	}
}

// StreamEventType identifies the kind of incremental event emitted by Provider.Stream.
type StreamEventType string

const (
	// StreamEventTextDelta carries an incremental assistant text chunk.
	StreamEventTextDelta StreamEventType = "text_delta"
	// StreamEventThinkingDelta carries an incremental assistant reasoning chunk.
	StreamEventThinkingDelta StreamEventType = "thinking_delta"
	// StreamEventThinkingSignature carries a vendor thinking verification signature.
	StreamEventThinkingSignature StreamEventType = "thinking_signature"
	// StreamEventRedactedThinking carries an opaque encrypted reasoning block that must be echoed verbatim.
	StreamEventRedactedThinking StreamEventType = "redacted_thinking"
	// StreamEventToolUseStart signals the start of a tool call with its ID and name.
	StreamEventToolUseStart StreamEventType = "tool_use_start"
	// StreamEventToolUseDelta carries an incremental JSON argument fragment for a tool call.
	StreamEventToolUseDelta StreamEventType = "tool_use_delta"
	// StreamEventToolUseEnd signals completion of a tool call with finalized input JSON.
	StreamEventToolUseEnd StreamEventType = "tool_use_end"
	// StreamEventUsage carries the latest cumulative normalized 5-bucket token snapshot (not a delta).
	StreamEventUsage StreamEventType = "usage"
	// StreamEventDone marks normal stream completion with the terminal StopReason.
	StreamEventDone StreamEventType = "done"
	// StreamEventError reports a stream-level error before or during generation.
	StreamEventError StreamEventType = "error"
)

// IsValid reports whether t is a supported StreamEventType.
func (t StreamEventType) IsValid() bool {
	switch t {
	case StreamEventTextDelta,
		StreamEventThinkingDelta,
		StreamEventThinkingSignature,
		StreamEventRedactedThinking,
		StreamEventToolUseStart,
		StreamEventToolUseDelta,
		StreamEventToolUseEnd,
		StreamEventUsage,
		StreamEventDone,
		StreamEventError:
		return true
	default:
		return false
	}
}
