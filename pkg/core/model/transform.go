package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

const (
	// OmittedHistoryImagePlaceholder replaces historical media blocks when targeting a text-only model.
	OmittedHistoryImagePlaceholder = "[历史图片已省略：当前模型不支持图像输入]"

	maxToolUseIDLenOpenAICompletions = 40
	maxToolUseIDLenDefault           = 64
	toolUseIDHashBytes               = 4
	syntheticOrphanToolResultOutput  = "No result provided"
)

type pendingToolCall struct {
	rawID    string
	normID   string
	toolName string
	resolved bool
}

// TransformMessages returns a provider-safe deep copy of msgs adapted for target.
//
// It is a strict pure function that never mutates msgs or any nested Content,
// ToolInput, Media, or Usage data:
//   - Native thinking signatures (Signature), redacted thinking payloads
//     (BlockTypeRedactedThinking), and Gemini ThoughtSignature are kept only when
//     an assistant message's provenance matches target on provider, wire_api, and
//     model (all non-empty). For protocols that mandate a block-level signature on
//     every native thinking block (anthropic-messages and openai-responses),
//     unsigned thinking blocks are also safely downgraded even on the same model
//     (e.g., max_tokens truncation before signature_delta). Across different
//     providers, wire APIs, or models, thinking blocks with text are downgraded to
//     plain text blocks, empty thinking and redacted_thinking blocks are dropped
//     (never downgraded to visible text), and all Signature and ThoughtSignature
//     fields are stripped.
//   - Tool call IDs are normalized to target.WireAPI's character set and length
//     constraints, and matching tool_result.tool_use_id values are remapped 1:1
//     (backfilling missing ToolName from the matched tool_use for Gemini safety).
//   - Aborted and error assistant messages (along with any dangling tool results
//     belonging exclusively to them) are skipped.
//   - Orphan tool_use blocks without a paired tool_result receive synthetic error
//     tool_result blocks (IsError: true), coalesced into the trailing tool_result
//     message when partial results already exist or appended before the next
//     non-tool-result turn / end of history.
func TransformMessages(msgs []Message, target ModelSpec) []Message {
	if msgs == nil {
		return nil
	}

	out := make([]Message, 0, len(msgs))
	supportsImage := target.SupportsImageInput()
	normalizer := newToolUseIDNormalizer(target.WireAPI)
	lastMapped := make(map[string]string)
	skippedToolUseIDs := make(map[string]struct{})
	var pending []pendingToolCall

	flushPending := func() {
		if blocks := buildSyntheticOrphanBlocks(pending); len(blocks) > 0 {
			if len(out) > 0 && out[len(out)-1].Role == RoleToolResult {
				out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			} else {
				out = append(out, Message{
					Role:    RoleToolResult,
					Content: blocks,
				})
			}
		}
		pending = pending[:0]
	}

	for i := range msgs {
		msg := msgs[i]
		switch msg.Role {
		case RoleAssistant:
			if msg.StopReason == StopReasonAborted || msg.StopReason == StopReasonError {
				recordSkippedToolUses(msg.Content, skippedToolUseIDs)
				continue
			}

			transformed, newPending, keep := transformAssistantMessage(msg, target, normalizer, lastMapped)
			if !keep {
				continue
			}

			flushPending()
			clear(skippedToolUseIDs)
			out = append(out, transformed)
			pending = append(pending, newPending...)

		case RoleToolResult:
			transformed, keep := transformToolResultMessage(msg, supportsImage, pending, skippedToolUseIDs, normalizer, lastMapped)
			if !keep {
				continue
			}
			out = append(out, transformed)

		default:
			flushPending()
			clear(skippedToolUseIDs)
			out = append(out, transformUserMessage(msg, supportsImage))
		}
	}

	flushPending()
	return out
}

func isSameModel(msg Message, target ModelSpec) bool {
	return msg.Provider != "" &&
		msg.WireAPI != "" &&
		msg.Model != "" &&
		msg.Provider == target.Provider &&
		msg.WireAPI == target.WireAPI &&
		msg.Model == target.Model
}

func requiresThinkingSignature(wireAPI WireAPI) bool {
	return wireAPI == WireAPIAnthropicMessages || wireAPI == WireAPIOpenAIResponses
}

func recordSkippedToolUses(blocks []ContentBlock, skipped map[string]struct{}) {
	for i := range blocks {
		if blocks[i].Type == BlockTypeToolUse {
			skipped[blocks[i].ToolUseID] = struct{}{}
		}
	}
}

func transformAssistantMessage(
	msg Message,
	target ModelSpec,
	normalizer *toolUseIDNormalizer,
	lastMapped map[string]string,
) (Message, []pendingToolCall, bool) {
	sameModel := isSameModel(msg, target)
	cleaned := make([]ContentBlock, 0, len(msg.Content))
	var pending []pendingToolCall

	for i := range msg.Content {
		b := msg.Content[i].Clone()
		switch b.Type {
		case BlockTypeThinking:
			if sameModel && (!requiresThinkingSignature(target.WireAPI) || b.Signature != "") {
				if b.Signature == "" && b.ThoughtSignature == "" && strings.TrimSpace(b.Text) == "" {
					continue
				}
				cleaned = append(cleaned, b)
				continue
			}
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			cleaned = append(cleaned, ContentBlock{
				Type: BlockTypeText,
				Text: b.Text,
			})

		case BlockTypeRedactedThinking:
			if !sameModel || target.WireAPI != WireAPIAnthropicMessages || b.RedactedData == "" {
				continue
			}
			cleaned = append(cleaned, ContentBlock{
				Type:         BlockTypeRedactedThinking,
				RedactedData: b.RedactedData,
			})

		case BlockTypeToolUse:
			if !sameModel {
				b.Signature = ""
				b.ThoughtSignature = ""
			}
			rawID := b.ToolUseID
			normID := normalizer.allocate(rawID)
			b.ToolUseID = normID
			if rawID != "" {
				lastMapped[rawID] = normID
			}
			cleaned = append(cleaned, b)
			pending = append(pending, pendingToolCall{
				rawID:    rawID,
				normID:   normID,
				toolName: b.ToolName,
			})

		default:
			if !sameModel {
				b.Signature = ""
				b.ThoughtSignature = ""
			}
			cleaned = append(cleaned, b)
		}
	}

	if len(cleaned) == 0 {
		return Message{}, nil, false
	}

	cp := msg
	cp.Content = cleaned
	cp.Usage = msg.Usage.Clone()
	return cp, pending, true
}

func transformUserMessage(msg Message, supportsImage bool) Message {
	cp := msg.Clone()
	if supportsImage {
		return cp
	}
	for i := range cp.Content {
		if cp.Content[i].Type == BlockTypeMedia {
			cp.Content[i] = ContentBlock{
				Type: BlockTypeText,
				Text: OmittedHistoryImagePlaceholder,
			}
		}
	}
	return cp
}

func transformToolResultMessage(
	msg Message,
	supportsImage bool,
	pending []pendingToolCall,
	skippedToolUseIDs map[string]struct{},
	normalizer *toolUseIDNormalizer,
	lastMapped map[string]string,
) (Message, bool) {
	cleaned := make([]ContentBlock, 0, len(msg.Content))

	for i := range msg.Content {
		b := msg.Content[i].Clone()
		switch b.Type {
		case BlockTypeToolResult:
			var keep bool
			b, keep = remapToolResultBlock(b, pending, skippedToolUseIDs, normalizer, lastMapped)
			if !keep {
				continue
			}
		case BlockTypeMedia:
			if !supportsImage {
				b = ContentBlock{
					Type: BlockTypeText,
					Text: OmittedHistoryImagePlaceholder,
				}
			}
		}
		cleaned = append(cleaned, b)
	}

	if len(cleaned) == 0 {
		return Message{}, false
	}

	cp := msg
	cp.Content = cleaned
	cp.Usage = msg.Usage.Clone()
	return cp, true
}

func remapToolResultBlock(
	b ContentBlock,
	pending []pendingToolCall,
	skippedToolUseIDs map[string]struct{},
	normalizer *toolUseIDNormalizer,
	lastMapped map[string]string,
) (ContentBlock, bool) {
	if normID, toolName, matched := resolvePendingToolCall(pending, b.ToolUseID); matched {
		b.ToolUseID = normID
		if b.ToolName == "" && toolName != "" {
			b.ToolName = toolName
		}
		return b, true
	}
	if _, wasSkipped := skippedToolUseIDs[b.ToolUseID]; wasSkipped {
		return ContentBlock{}, false
	}
	if mapped, ok := lastMapped[b.ToolUseID]; ok {
		b.ToolUseID = mapped
		return b, true
	}
	rawID := b.ToolUseID
	normID := normalizer.allocate(rawID)
	if rawID != "" {
		lastMapped[rawID] = normID
	}
	b.ToolUseID = normID
	return b, true
}

func resolvePendingToolCall(pending []pendingToolCall, rawID string) (string, string, bool) {
	for i := range pending {
		if !pending[i].resolved && pending[i].rawID == rawID {
			pending[i].resolved = true
			return pending[i].normID, pending[i].toolName, true
		}
	}
	return "", "", false
}

func buildSyntheticOrphanBlocks(pending []pendingToolCall) []ContentBlock {
	var blocks []ContentBlock
	for i := range pending {
		if pending[i].resolved {
			continue
		}
		blocks = append(blocks, ContentBlock{
			Type:       BlockTypeToolResult,
			ToolUseID:  pending[i].normID,
			ToolName:   pending[i].toolName,
			ToolOutput: syntheticOrphanToolResultOutput,
			IsError:    true,
		})
	}
	return blocks
}

type toolUseIDNormalizer struct {
	maxLen   int
	used     map[string]struct{}
	emptySeq int
}

func newToolUseIDNormalizer(wireAPI WireAPI) *toolUseIDNormalizer {
	return &toolUseIDNormalizer{
		maxLen: maxToolUseIDLength(wireAPI),
		used:   make(map[string]struct{}),
	}
}

func maxToolUseIDLength(wireAPI WireAPI) int {
	switch wireAPI {
	case WireAPIOpenAICompletions:
		return maxToolUseIDLenOpenAICompletions
	case WireAPIAnthropicMessages, WireAPIGoogleGemini, WireAPIOpenAIResponses:
		return maxToolUseIDLenDefault
	default:
		return maxToolUseIDLenDefault
	}
}

func (n *toolUseIDNormalizer) allocate(rawID string) string {
	if rawID == "" {
		for {
			n.emptySeq++
			candidate := "call_" + strconv.Itoa(n.emptySeq)
			if _, exists := n.used[candidate]; !exists {
				n.used[candidate] = struct{}{}
				return candidate
			}
		}
	}

	base := sanitizeToolUseID(rawID, n.maxLen)
	if _, exists := n.used[base]; !exists {
		n.used[base] = struct{}{}
		return base
	}

	for suffix := 2; ; suffix++ {
		tag := "_" + strconv.Itoa(suffix)
		prefix := base
		if len(prefix)+len(tag) > n.maxLen {
			prefix = prefix[:n.maxLen-len(tag)]
		}
		candidate := prefix + tag
		if _, exists := n.used[candidate]; !exists {
			n.used[candidate] = struct{}{}
			return candidate
		}
	}
}

func sanitizeToolUseID(rawID string, maxLen int) string {
	if isValidToolUseID(rawID, maxLen) {
		return rawID
	}

	var sb strings.Builder
	sb.Grow(len(rawID))
	for _, r := range rawID {
		if isAllowedToolUseIDRune(r) {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	sanitized := sb.String()
	if len(sanitized) <= maxLen {
		return sanitized
	}

	sum := sha256.Sum256([]byte(rawID))
	hashHex := hex.EncodeToString(sum[:toolUseIDHashBytes])
	prefixLen := maxLen - len(hashHex) - 1
	return sanitized[:prefixLen] + "_" + hashHex
}

func isValidToolUseID(id string, maxLen int) bool {
	if id == "" || len(id) > maxLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !isAllowedToolUseIDRune(rune(c)) {
			return false
		}
	}
	return true
}

func isAllowedToolUseIDRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '_' || r == '-'
}
