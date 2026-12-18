package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/model"
)

const (
	maxToolNameLength = 64

	// MetadataKeyWaitForTaskID is the canonical Result.Metadata key naming a
	// background task ID that the current Run should suspend waiting for.
	MetadataKeyWaitForTaskID = "wait_for_task_id"
)

var (
	// ErrInvalidTool indicates a nil tool, invalid tool name, or invalid SideEffect declaration.
	ErrInvalidTool = errors.New("invalid tool")
	// ErrDuplicateTool indicates a tool name is already registered or repeated in a batch.
	ErrDuplicateTool = errors.New("duplicate tool name")
	// ErrInvalidSchema indicates a tool's parameter schema is not a valid JSON object.
	ErrInvalidSchema = errors.New("invalid tool schema")
	// ErrInvalidProfile indicates an unrecognized or empty ToolProfile.
	ErrInvalidProfile = errors.New("invalid tool profile")
	// ErrInvalidPolicy indicates a PolicyHook returned an unrecognized or empty PolicyVerdict.
	ErrInvalidPolicy = errors.New("invalid policy decision")
)

// SideEffect classifies the mutation and crash-recovery safety of a tool.
// Only SideEffectReadOnly may run concurrently or be auto-rerun on crash recovery;
// unknown, empty, and unrecognized values are conservatively treated as non-read-only (Issue #5 §3.2).
type SideEffect string

const (
	// SideEffectReadOnly marks pure observation tools with no persistent or external side effects.
	SideEffectReadOnly SideEffect = "read_only"
	// SideEffectMutating marks tools that modify files, memory, state, or invoke external commands.
	SideEffectMutating SideEffect = "mutating"
	// SideEffectUnknown marks tools whose side effects cannot be statically proven (e.g. unwhitelisted MCP).
	SideEffectUnknown SideEffect = "unknown"
)

// IsValid reports whether s is a defined SideEffect enum value.
func (s SideEffect) IsValid() bool {
	return s == SideEffectReadOnly || s == SideEffectMutating || s == SideEffectUnknown
}

// IsReadOnly reports whether s is explicitly declared read-only.
func (s SideEffect) IsReadOnly() bool { return s == SideEffectReadOnly }

// CanAutoRerun reports whether an interrupted running action with s may be safely rerun.
func (s SideEffect) CanAutoRerun() bool { return s == SideEffectReadOnly }

// Effective returns s if valid, or SideEffectUnknown for empty/unrecognized values.
func (s SideEffect) Effective() SideEffect {
	if s.IsValid() {
		return s
	}
	return SideEffectUnknown
}

// mergeSideEffect conservatively combines a tool's static SideEffect with a
// per-call classification: invalid static declarations fail closed to
// SideEffectUnknown, empty callSE inherits staticSE, and statically mutating
// tools can never be downgraded to SideEffectReadOnly.
func mergeSideEffect(staticSE, callSE SideEffect) SideEffect {
	if !staticSE.IsValid() {
		return SideEffectUnknown
	}
	if callSE == "" {
		return staticSE
	}
	eff := callSE.Effective()
	if staticSE == SideEffectMutating && eff == SideEffectReadOnly {
		return SideEffectMutating
	}
	return eff
}

// Call carries a single stateless tool invocation request from the runtime loop.
type Call struct {
	ToolUseID string          `json:"tool_use_id"`
	ToolName  string          `json:"tool_name"`
	Input     json.RawMessage `json:"input,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	ActionID  string          `json:"action_id,omitempty"`
	StepNo    int             `json:"step_no,omitempty"`
}

// Clone returns a deep copy of c with an independent Input byte buffer.
func (c Call) Clone() Call {
	cp := c
	cp.Input = bytes.Clone(c.Input)
	return cp
}

// Result captures the output produced by executing a stateless Tool.
// When WaitForTaskID is non-empty (and IsError is false), the runtime suspends
// the current Run to release its scheduler worker until that background task
// finishes (or immediately delivers the completion if it already arrived).
type Result struct {
	Output        string            `json:"output,omitempty"`
	IsError       bool              `json:"is_error,omitempty"`
	EditDiffRef   string            `json:"edit_diff_ref,omitempty"`
	Media         *model.Media      `json:"media,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	WaitForTaskID string            `json:"wait_for_task_id,omitempty"`
}

// ResolvedWaitForTaskID returns the trimmed background task ID declared by r,
// checking WaitForTaskID first and falling back to Metadata[MetadataKeyWaitForTaskID].
// Error results never trigger a wait suspension.
func (r Result) ResolvedWaitForTaskID() string {
	if r.IsError {
		return ""
	}
	if id := strings.TrimSpace(r.WaitForTaskID); id != "" {
		return id
	}
	if len(r.Metadata) > 0 {
		return strings.TrimSpace(r.Metadata[MetadataKeyWaitForTaskID])
	}
	return ""
}

// Clone returns a deep copy of r with independent Media and Metadata buffers.
func (r Result) Clone() Result {
	cp := r
	cp.Media = r.Media.Clone()
	cp.Metadata = maps.Clone(r.Metadata)
	return cp
}

// ToContentBlock converts r into a Canonical IR tool_result ContentBlock.
func (r Result) ToContentBlock(toolUseID, toolName string) model.ContentBlock {
	return model.ContentBlock{
		Type: model.BlockTypeToolResult, ToolUseID: toolUseID, ToolName: toolName,
		ToolOutput: r.Output, IsError: r.IsError, Media: r.Media.Clone(),
	}
}

// Tool defines the stateless contract implemented by standard, module, and custom SDK tools.
// Read-only implementations must be safe for concurrent Execute calls.
type Tool interface {
	Name() string
	Description() string
	Schema() json.RawMessage
	SideEffect() SideEffect
	Execute(ctx context.Context, call Call) (Result, error)
}

// CallMetadata holds per-call target and side-effect classification resolved before execution.
type CallMetadata struct {
	ResolvedTarget string     `json:"resolved_target,omitempty"`
	SideEffect     SideEffect `json:"side_effect"`
}

// CallClassifier is an optional interface implemented by dispatch tools (such as call_mcp_tool)
// whose resolved target and effective SideEffect depend on Call.Input.
type CallClassifier interface {
	ClassifyCall(ctx context.Context, call Call) (CallMetadata, error)
}

// ResolveCallMetadata determines the call's target and conservative effective SideEffect.
func ResolveCallMetadata(ctx context.Context, t Tool, call Call) (CallMetadata, error) {
	if isNilValue(t) {
		return CallMetadata{SideEffect: SideEffectUnknown}, fmt.Errorf("%w: nil tool", ErrInvalidTool)
	}
	staticSE := t.SideEffect()
	if classifier, ok := t.(CallClassifier); ok {
		meta, err := classifier.ClassifyCall(ctx, call.Clone())
		if err != nil {
			return CallMetadata{ResolvedTarget: meta.ResolvedTarget, SideEffect: SideEffectUnknown}, err
		}
		meta.SideEffect = mergeSideEffect(staticSE, meta.SideEffect)
		return meta, nil
	}
	return CallMetadata{SideEffect: staticSE.Effective()}, nil
}

// Definition captures a tool's validated metadata and compacted JSON Schema.
type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	SideEffect  SideEffect      `json:"side_effect"`
}

// Clone returns a deep copy of d with an independent Parameters buffer.
func (d Definition) Clone() Definition {
	cp := d
	cp.Parameters = bytes.Clone(d.Parameters)
	return cp
}

// Validate checks that d has a valid name, SideEffect, and JSON object schema.
func (d Definition) Validate() error {
	_, err := buildDefinition(d.Name, d.Description, d.Parameters, d.SideEffect)
	return err
}

// ToModel converts d into a Layer 1 model.ToolDefinition with a cloned Parameters buffer.
func (d Definition) ToModel() model.ToolDefinition {
	return model.ToolDefinition{Name: d.Name, Description: d.Description, Parameters: bytes.Clone(d.Parameters)}
}

// DefinitionOf validates t and constructs an immutable Definition snapshot.
func DefinitionOf(t Tool) (Definition, error) {
	if isNilValue(t) {
		return Definition{}, fmt.Errorf("%w: nil tool", ErrInvalidTool)
	}
	return buildDefinition(t.Name(), t.Description(), t.Schema(), t.SideEffect())
}

// ToModelDefinitions converts defs into Layer 1 model.ToolDefinitions with cloned Parameters.
func ToModelDefinitions(defs []Definition) []model.ToolDefinition {
	out := make([]model.ToolDefinition, len(defs))
	for i := range defs {
		out[i] = defs[i].ToModel()
	}
	return out
}

func buildDefinition(name, desc string, rawSchema json.RawMessage, se SideEffect) (Definition, error) {
	if err := validateToolName(name); err != nil {
		return Definition{}, err
	}
	if !se.IsValid() {
		return Definition{}, fmt.Errorf("%w: tool %q has invalid side_effect %q", ErrInvalidTool, name, se)
	}
	params, err := normalizeSchema(rawSchema)
	if err != nil {
		return Definition{}, fmt.Errorf("tool %q: %w", name, err)
	}
	return Definition{Name: name, Description: desc, Parameters: params, SideEffect: se}, nil
}

func validateToolName(name string) error {
	if name == "" || len(name) > maxToolNameLength {
		return fmt.Errorf("%w: name %q must be 1..%d characters", ErrInvalidTool, name, maxToolNameLength)
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		isLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		isDigit := b >= '0' && b <= '9'
		if i == 0 && !isLetter && b != '_' {
			return fmt.Errorf("%w: name %q must start with [A-Za-z_]", ErrInvalidTool, name)
		}
		if i > 0 && !isLetter && !isDigit && b != '_' && b != '-' {
			return fmt.Errorf("%w: name %q contains disallowed character %q", ErrInvalidTool, name, b)
		}
	}
	return nil
}

func normalizeSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: schema must not be whitespace-only", ErrInvalidSchema)
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: schema must be a JSON object", ErrInvalidSchema)
	}
	if !utf8.Valid(trimmed) {
		return nil, fmt.Errorf("%w: schema must be valid UTF-8", ErrInvalidSchema)
	}
	var buf bytes.Buffer
	buf.Grow(len(trimmed))
	if err := json.Compact(&buf, trimmed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSchema, err)
	}
	return json.RawMessage(buf.Bytes()), nil
}
