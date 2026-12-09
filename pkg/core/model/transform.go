package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

const (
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
//   - Native thinking signatures (Signature) and Gemini ThoughtSignature are kept
//     only when an assistant message's provenance matches target on provider,
//     wire_api, and model (all non-empty). Across different providers, wire APIs,
//     or models, thinking blocks with text are safely downgraded to plain text
//     blocks, empty/redacted thinking blocks are dropped, and all Signature and
//     ThoughtSignature fields are stripped.
//   - Tool call IDs are normalized to target.WireAPI's character set and length
//     constraints, and matching tool_result.tool_use_id values are remapped 1:1.
//   - Aborted and error assistant messages (along with any dangling tool results
//     belonging exclusively to them) are skipped.
//   - Orphan tool_use blocks without a paired tool_result receive a synthetic
//     error tool_result (IsError: true) before the next non-tool-result turn or
//     at the end of the message history.
func TransformMessages(msgs []Message, target ModelSpec) []Message {
	if msgs == nil {
		return nil
	}

	out := make([]Message, 0, len(msgs))
	normalizer := newToolUseIDNormalizer(target.WireAPI)
	lastMapped := make(map[string]string)
	skippedToolUseIDs := make(map[string]struct{})
	var pending []pendingToolCall

	flushPending := func() {
		if synth, ok := buildSyntheticOrphanResult(pending); ok {
			out = append(out, synth)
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

			flushPending()
			clear(skippedToolUseIDs)

			transformed, newPending, keep := transformAssistantMessage(msg, target, normalizer, lastMapped)
			if !keep {
				continue
			}
			out = append(out, transformed)
			pending = append(pending, newPending...)

		case RoleToolResult:
			transformed, keep := transformToolResultMessage(msg, pending, skippedToolUseIDs, normalizer, lastMapped)
			if !keep {
				continue
			}
			out = append(out, transformed)

		default:
			flushPending()
			clear(skippedToolUseIDs)
			out = append(out, msg.Clone())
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

func recordSkippedToolUses(blocks []ContentBlock, skipped map[string]struct{}) {
	for i := range blocks {
		if blocks[i].Type == BlockTypeToolUse && blocks[i].ToolUseID != "" {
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
			if sameModel {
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

func transformToolResultMessage(
	msg Message,
	pending []pendingToolCall,
	skippedToolUseIDs map[string]struct{},
	normalizer *toolUseIDNormalizer,
	lastMapped map[string]string,
) (Message, bool) {
	cleaned := make([]ContentBlock, 0, len(msg.Content))

	for i := range msg.Content {
		b := msg.Content[i].Clone()
		if b.Type == BlockTypeToolResult {
			var keep bool
			b, keep = remapToolResultBlock(b, pending, skippedToolUseIDs, normalizer, lastMapped)
			if !keep {
				continue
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
	if normID, matched := resolvePendingToolCall(pending, b.ToolUseID); matched {
		b.ToolUseID = normID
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

func resolvePendingToolCall(pending []pendingToolCall, rawID string) (string, bool) {
	for i := range pending {
		if !pending[i].resolved && pending[i].rawID == rawID {
			pending[i].resolved = true
			return pending[i].normID, true
		}
	}
	return "", false
}

func buildSyntheticOrphanResult(pending []pendingToolCall) (Message, bool) {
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
	if len(blocks) == 0 {
		return Message{}, false
	}
	return Message{
		Role:    RoleToolResult,
		Content: blocks,
	}, true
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
