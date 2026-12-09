package testkit

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/wax0629/eri/pkg/core/model"
)

// Ptr returns a pointer to v for compact test literal construction.
func Ptr[T any](v T) *T {
	return &v
}

// AssertJSONRoundtrip marshals input to JSON, unmarshals it back into a fresh T,
// and fails tb if the round-tripped value differs via reflect.DeepEqual.
func AssertJSONRoundtrip[T any](tb testing.TB, input T) {
	tb.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		tb.Fatalf("json.Marshal(%T) error: %v", input, err)
	}
	var decoded T
	if err := json.Unmarshal(raw, &decoded); err != nil {
		tb.Fatalf("json.Unmarshal(%T) error: %v (raw=%s)", input, err, string(raw))
	}
	if !reflect.DeepEqual(decoded, input) {
		tb.Fatalf("roundtrip mismatch for %T:\n got: %#v\nwant: %#v\njson: %s", input, decoded, input, string(raw))
	}
}

// Spec constructs a minimal ModelSpec identifying provider, wireAPI, and modelID.
func Spec(provider string, wireAPI model.WireAPI, modelID string) model.ModelSpec {
	return model.ModelSpec{
		Provider: provider,
		WireAPI:  wireAPI,
		Model:    modelID,
	}
}

// TextBlock constructs a plain-text ContentBlock.
func TextBlock(text string) model.ContentBlock {
	return model.ContentBlock{
		Type: model.BlockTypeText,
		Text: text,
	}
}

// ThinkingBlock constructs a thinking ContentBlock with an optional vendor signature.
func ThinkingBlock(text, signature string) model.ContentBlock {
	return model.ContentBlock{
		Type:      model.BlockTypeThinking,
		Text:      text,
		Signature: signature,
	}
}

// GeminiThinkingBlock constructs a thinking ContentBlock carrying a Gemini ThoughtSignature.
func GeminiThinkingBlock(text, thoughtSignature string) model.ContentBlock {
	return model.ContentBlock{
		Type:             model.BlockTypeThinking,
		Text:             text,
		ThoughtSignature: thoughtSignature,
	}
}

// ToolUseBlock constructs a tool_use ContentBlock; empty rawInputJSON leaves ToolInput nil.
func ToolUseBlock(id, name, rawInputJSON string) model.ContentBlock {
	var raw json.RawMessage
	if rawInputJSON != "" {
		raw = json.RawMessage(rawInputJSON)
	}
	return model.ContentBlock{
		Type:      model.BlockTypeToolUse,
		ToolUseID: id,
		ToolName:  name,
		ToolInput: raw,
	}
}

// ToolResultBlock constructs a non-error tool_result ContentBlock.
func ToolResultBlock(toolUseID, toolName, output string) model.ContentBlock {
	return model.ContentBlock{
		Type:       model.BlockTypeToolResult,
		ToolUseID:  toolUseID,
		ToolName:   toolName,
		ToolOutput: output,
	}
}

// ToolErrorBlock constructs an error tool_result ContentBlock (IsError: true).
func ToolErrorBlock(toolUseID, toolName, output string) model.ContentBlock {
	return model.ContentBlock{
		Type:       model.BlockTypeToolResult,
		ToolUseID:  toolUseID,
		ToolName:   toolName,
		ToolOutput: output,
		IsError:    true,
	}
}

// MediaBlock constructs a multimodal media ContentBlock.
func MediaBlock(mime, url string, data []byte) model.ContentBlock {
	return model.ContentBlock{
		Type: model.BlockTypeMedia,
		Media: &model.Media{
			MIME: mime,
			URL:  url,
			Data: data,
		},
	}
}

// WithSignatures attaches Signature and/or ThoughtSignature to b and returns the updated block.
func WithSignatures(b model.ContentBlock, signature, thoughtSignature string) model.ContentBlock {
	b.Signature = signature
	b.ThoughtSignature = thoughtSignature
	return b
}

// UserMsg constructs a user-role Message containing blocks.
func UserMsg(blocks ...model.ContentBlock) model.Message {
	return model.Message{
		Role:    model.RoleUser,
		Content: blocks,
	}
}

// UserText constructs a single-text-block user Message.
func UserText(text string) model.Message {
	return UserMsg(TextBlock(text))
}

// AssistantMsg constructs an assistant Message stamped with spec's provenance and stop reason.
func AssistantMsg(spec model.ModelSpec, stop model.StopReason, blocks ...model.ContentBlock) model.Message {
	return model.Message{
		Role:       model.RoleAssistant,
		Content:    blocks,
		Provider:   spec.Provider,
		WireAPI:    spec.WireAPI,
		Model:      spec.Model,
		StopReason: stop,
	}
}

// ToolResultMsg constructs a tool_result-role Message containing blocks.
func ToolResultMsg(blocks ...model.ContentBlock) model.Message {
	return model.Message{
		Role:    model.RoleToolResult,
		Content: blocks,
	}
}
