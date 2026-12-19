package telemetry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/model"
)

const (
	bodyFormatEmpty      = "empty"
	bodyFormatJSONObject = "json_object"
	bodyFormatRaw        = "raw"

	maxJSONScanDepth = 128
	maxParamPreview  = 256
)

type scannedBlock struct {
	Layer           ContextLayer
	Kind            BlockKind
	FieldPath       string
	Label           string
	ContentType     string
	ContentHash     string
	ByteSize        int
	EstimatedTokens int
	Prefix          []byte
	RawBytes        []byte
	spanStart       int
	spanEnd         int
}

type chunkedBody struct {
	Format          string
	BodySHA256      string
	BodyBytes       int
	EstimatedTokens int
	Blocks          []scannedBlock
	BodySuffix      []byte
	Params          map[string]string
}

// EstimateTokens computes a deterministic, conservative local token estimate for raw UTF-8/JSON bytes.
// ASCII bytes are estimated at ceil(bytes/4) and non-ASCII runes (such as CJK) at 1 token per rune.
func EstimateTokens(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	asciiBytes := 0
	nonASCIIRunes := 0
	for i := 0; i < len(data); {
		if data[i] < utf8.RuneSelf {
			asciiBytes++
			i++
			continue
		}
		_, size := utf8.DecodeRune(data[i:])
		nonASCIIRunes++
		i += size
	}
	est := (asciiBytes+3)/4 + nonASCIIRunes
	if est < 1 {
		return 1
	}
	return est
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func chunkWireBody(body []byte, wireAPI model.WireAPI, hints *LayerHints, estimator func([]byte) int) chunkedBody {
	if estimator == nil {
		estimator = EstimateTokens
	}
	if len(body) == 0 {
		return chunkedBody{
			Format:     bodyFormatEmpty,
			BodySHA256: sha256HexBytes(nil),
			BodyBytes:  0,
		}
	}

	bodyHash := sha256HexBytes(body)
	if parsed, ok := tryChunkJSONObject(body, bodyHash, wireAPI, hints, estimator); ok {
		return parsed
	}
	return buildRawChunkedBody(body, bodyHash, estimator)
}

func buildRawChunkedBody(body []byte, bodyHash string, estimator func([]byte) int) chunkedBody {
	est := max(estimator(body), 0)
	return chunkedBody{
		Format:          bodyFormatRaw,
		BodySHA256:      bodyHash,
		BodyBytes:       len(body),
		EstimatedTokens: est,
		Blocks: []scannedBlock{
			{
				Layer:           LayerUnknown,
				Kind:            BlockKindRaw,
				FieldPath:       "$",
				Label:           "raw",
				ContentType:     "application/octet-stream",
				ContentHash:     bodyHash,
				ByteSize:        len(body),
				EstimatedTokens: est,
				RawBytes:        bytes.Clone(body),
				spanStart:       0,
				spanEnd:         len(body),
			},
		},
	}
}

func tryChunkJSONObject(body []byte, bodyHash string, wireAPI model.WireAPI, hints *LayerHints, estimator func([]byte) int) (chunkedBody, bool) {
	if !json.Valid(body) {
		return chunkedBody{}, false
	}
	objStart := skipJSONWhitespace(body, 0)
	if objStart >= len(body) || body[objStart] != '{' {
		return chunkedBody{}, false
	}
	objEnd, ok := scanJSONValue(body, objStart, 0)
	if !ok || skipJSONWhitespace(body, objEnd) != len(body) {
		return chunkedBody{}, false
	}

	members, ok := scanJSONObjectMembers(body, objStart, objEnd)
	if !ok {
		return chunkedBody{}, false
	}
	if len(members) == 0 {
		return chunkedBody{
			Format:     bodyFormatJSONObject,
			BodySHA256: bodyHash,
			BodyBytes:  len(body),
			BodySuffix: bytes.Clone(body),
		}, true
	}

	var blocks []scannedBlock
	params := make(map[string]string)

	for _, m := range members {
		val := body[m.valStart:m.valEnd]
		switch m.key {
		case "system", "instructions", "systemInstruction":
			if len(val) > 0 && val[0] == '[' {
				elems, ok := scanJSONArrayElements(body, m.valStart, m.valEnd)
				if ok && len(elems) > 0 {
					for i, elem := range elems {
						blocks = append(blocks, scannedBlock{
							Layer:       Layer1Static,
							Kind:        BlockKindSystem,
							FieldPath:   fmt.Sprintf("%s[%d]", m.key, i),
							Label:       m.key,
							ContentType: "application/json",
							spanStart:   elem.start,
							spanEnd:     elem.end,
						})
					}
					continue
				}
			}
			blocks = append(blocks, scannedBlock{
				Layer:       Layer1Static,
				Kind:        BlockKindSystem,
				FieldPath:   m.key,
				Label:       m.key,
				ContentType: "application/json",
				spanStart:   m.valStart,
				spanEnd:     m.valEnd,
			})

		case "tools":
			if len(val) > 0 && val[0] == '[' {
				elems, ok := scanJSONArrayElements(body, m.valStart, m.valEnd)
				if ok && len(elems) > 0 {
					for i, elem := range elems {
						if decls, matched := scanGeminiFunctionDeclarations(body, elem.start, elem.end); matched {
							for j, decl := range decls {
								blocks = append(blocks, scannedBlock{
									Layer:       Layer1Static,
									Kind:        BlockKindTool,
									FieldPath:   fmt.Sprintf("tools[%d].functionDeclarations[%d]", i, j),
									Label:       extractToolLabel(body[decl.start:decl.end]),
									ContentType: "application/json",
									spanStart:   decl.start,
									spanEnd:     decl.end,
								})
							}
							continue
						}
						blocks = append(blocks, scannedBlock{
							Layer:       Layer1Static,
							Kind:        BlockKindTool,
							FieldPath:   fmt.Sprintf("tools[%d]", i),
							Label:       extractToolLabel(body[elem.start:elem.end]),
							ContentType: "application/json",
							spanStart:   elem.start,
							spanEnd:     elem.end,
						})
					}
					continue
				}
			}
			blocks = append(blocks, scannedBlock{
				Layer:       Layer1Static,
				Kind:        BlockKindTool,
				FieldPath:   "tools",
				Label:       "tools",
				ContentType: "application/json",
				spanStart:   m.valStart,
				spanEnd:     m.valEnd,
			})

		case "messages", "contents", "input":
			if len(val) > 0 && val[0] == '[' {
				elems, ok := scanJSONArrayElements(body, m.valStart, m.valEnd)
				if ok && len(elems) > 0 {
					for i, elem := range elems {
						kind, layer, label := classifyMessageBlock(wireAPI, i, body[elem.start:elem.end], hints)
						blocks = append(blocks, scannedBlock{
							Layer:       layer,
							Kind:        kind,
							FieldPath:   fmt.Sprintf("%s[%d]", m.key, i),
							Label:       label,
							ContentType: "application/json",
							spanStart:   elem.start,
							spanEnd:     elem.end,
						})
					}
					continue
				}
			}
			blocks = append(blocks, scannedBlock{
				Layer:       Layer3History,
				Kind:        BlockKindMessage,
				FieldPath:   m.key,
				Label:       m.key,
				ContentType: "application/json",
				spanStart:   m.valStart,
				spanEnd:     m.valEnd,
			})

		default:
			blocks = append(blocks, scannedBlock{
				Layer:       LayerWireParam,
				Kind:        BlockKindParam,
				FieldPath:   m.key,
				Label:       m.key,
				ContentType: "application/json",
				spanStart:   m.valStart,
				spanEnd:     m.valEnd,
			})
			params[m.key] = compactParamPreview(val)
		}
	}

	// Stitch exact lossless prefix/suffix slices and compute per-block hashes & token estimates.
	cursor := 0
	totalTokens := 0
	for i := range blocks {
		if blocks[i].spanStart < cursor || blocks[i].spanEnd < blocks[i].spanStart || blocks[i].spanEnd > len(body) {
			return chunkedBody{}, false
		}
		blocks[i].Prefix = bytes.Clone(body[cursor:blocks[i].spanStart])
		raw := bytes.Clone(body[blocks[i].spanStart:blocks[i].spanEnd])
		blocks[i].RawBytes = raw
		blocks[i].ContentHash = sha256HexBytes(raw)
		blocks[i].ByteSize = len(raw)
		blocks[i].EstimatedTokens = max(estimator(raw), 0)
		totalTokens += blocks[i].EstimatedTokens
		cursor = blocks[i].spanEnd
	}
	suffix := bytes.Clone(body[cursor:])

	if len(params) == 0 {
		params = nil
	}
	return chunkedBody{
		Format:          bodyFormatJSONObject,
		BodySHA256:      bodyHash,
		BodyBytes:       len(body),
		EstimatedTokens: totalTokens,
		Blocks:          blocks,
		BodySuffix:      suffix,
		Params:          params,
	}, true
}

func classifyMessageBlock(wireAPI model.WireAPI, idx int, raw []byte, hints *LayerHints) (BlockKind, ContextLayer, string) {
	var meta struct {
		Role string `json:"role"`
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &meta)
	label := strings.TrimSpace(meta.Role)
	if label == "" {
		label = strings.TrimSpace(meta.Type)
	}

	// OpenAI Chat Completions puts Layer 1 system instructions in messages[0] with role system/developer.
	if (meta.Role == "system" || meta.Role == "developer") &&
		(wireAPI == "" || wireAPI == model.WireAPIOpenAICompletions || idx == 0) {
		return BlockKindSystem, Layer1Static, label
	}
	if hints != nil {
		if slices.Contains(hints.SummaryIndexes, idx) {
			return BlockKindSummary, Layer2Summary, label
		}
		if slices.Contains(hints.DynamicTailIndexes, idx) {
			return BlockKindDynamicTail, Layer4Tail, label
		}
	}
	return BlockKindMessage, Layer3History, label
}

func extractToolLabel(raw []byte) string {
	var top struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return "tool"
	}
	if strings.TrimSpace(top.Name) != "" {
		return strings.TrimSpace(top.Name)
	}
	if top.Function != nil && strings.TrimSpace(top.Function.Name) != "" {
		return strings.TrimSpace(top.Function.Name)
	}
	if strings.TrimSpace(top.Type) != "" {
		return strings.TrimSpace(top.Type)
	}
	return "tool"
}

func compactParamPreview(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) <= maxParamPreview {
		return trimmed
	}
	return trimmed[:maxParamPreview] + "..."
}

func scanGeminiFunctionDeclarations(body []byte, objStart, objEnd int) ([]jsonSpan, bool) {
	if objStart >= objEnd || body[objStart] != '{' {
		return nil, false
	}
	members, ok := scanJSONObjectMembers(body, objStart, objEnd)
	if !ok || len(members) != 1 || members[0].key != "functionDeclarations" {
		return nil, false
	}
	valStart, valEnd := members[0].valStart, members[0].valEnd
	if valStart >= valEnd || body[valStart] != '[' {
		return nil, false
	}
	elems, ok := scanJSONArrayElements(body, valStart, valEnd)
	if !ok || len(elems) == 0 {
		return nil, false
	}
	return elems, true
}

type jsonMemberSpan struct {
	key      string
	valStart int
	valEnd   int
}

type jsonSpan struct {
	start int
	end   int
}

func scanJSONObjectMembers(data []byte, start, end int) ([]jsonMemberSpan, bool) {
	if start >= end || data[start] != '{' {
		return nil, false
	}
	pos := skipJSONWhitespace(data, start+1)
	if pos < end && data[pos] == '}' {
		return nil, true
	}

	var members []jsonMemberSpan
	for pos < end {
		if data[pos] != '"' {
			return nil, false
		}
		keyEnd, _ := scanJSONStringEnd(data, pos)
		if keyEnd <= pos || keyEnd > end {
			return nil, false
		}
		var key string
		if err := json.Unmarshal(data[pos:keyEnd], &key); err != nil {
			return nil, false
		}
		pos = skipJSONWhitespace(data, keyEnd)
		if pos >= end || data[pos] != ':' {
			return nil, false
		}
		valStart := skipJSONWhitespace(data, pos+1)
		valEnd, ok := scanJSONValue(data, valStart, 1)
		if !ok || valEnd > end {
			return nil, false
		}
		members = append(members, jsonMemberSpan{
			key:      key,
			valStart: valStart,
			valEnd:   valEnd,
		})
		pos = skipJSONWhitespace(data, valEnd)
		if pos >= end {
			return nil, false
		}
		switch data[pos] {
		case ',':
			pos = skipJSONWhitespace(data, pos+1)
		case '}':
			return members, true
		default:
			return nil, false
		}
	}
	return nil, false
}

func scanJSONArrayElements(data []byte, start, end int) ([]jsonSpan, bool) {
	if start >= end || data[start] != '[' {
		return nil, false
	}
	pos := skipJSONWhitespace(data, start+1)
	if pos < end && data[pos] == ']' {
		return nil, true
	}

	var elems []jsonSpan
	for pos < end {
		elemStart := pos
		elemEnd, ok := scanJSONValue(data, elemStart, 1)
		if !ok || elemEnd > end {
			return nil, false
		}
		elems = append(elems, jsonSpan{start: elemStart, end: elemEnd})
		pos = skipJSONWhitespace(data, elemEnd)
		if pos >= end {
			return nil, false
		}
		switch data[pos] {
		case ',':
			pos = skipJSONWhitespace(data, pos+1)
		case ']':
			return elems, true
		default:
			return nil, false
		}
	}
	return nil, false
}

func scanJSONValue(data []byte, start, depth int) (int, bool) {
	if depth > maxJSONScanDepth || start >= len(data) {
		return -1, false
	}
	switch data[start] {
	case '"':
		end, _ := scanJSONStringEnd(data, start)
		return end, end > start
	case '{':
		pos := skipJSONWhitespace(data, start+1)
		if pos < len(data) && data[pos] == '}' {
			return pos + 1, true
		}
		for pos < len(data) {
			if data[pos] != '"' {
				return -1, false
			}
			keyEnd, _ := scanJSONStringEnd(data, pos)
			if keyEnd <= pos {
				return -1, false
			}
			pos = skipJSONWhitespace(data, keyEnd)
			if pos >= len(data) || data[pos] != ':' {
				return -1, false
			}
			valStart := skipJSONWhitespace(data, pos+1)
			valEnd, ok := scanJSONValue(data, valStart, depth+1)
			if !ok {
				return -1, false
			}
			pos = skipJSONWhitespace(data, valEnd)
			if pos >= len(data) {
				return -1, false
			}
			switch data[pos] {
			case ',':
				pos = skipJSONWhitespace(data, pos+1)
			case '}':
				return pos + 1, true
			default:
				return -1, false
			}
		}
		return -1, false
	case '[':
		pos := skipJSONWhitespace(data, start+1)
		if pos < len(data) && data[pos] == ']' {
			return pos + 1, true
		}
		for pos < len(data) {
			valEnd, ok := scanJSONValue(data, pos, depth+1)
			if !ok {
				return -1, false
			}
			pos = skipJSONWhitespace(data, valEnd)
			if pos >= len(data) {
				return -1, false
			}
			switch data[pos] {
			case ',':
				pos = skipJSONWhitespace(data, pos+1)
			case ']':
				return pos + 1, true
			default:
				return -1, false
			}
		}
		return -1, false
	case 't':
		if start+4 <= len(data) && string(data[start:start+4]) == "true" {
			return start + 4, true
		}
		return -1, false
	case 'f':
		if start+5 <= len(data) && string(data[start:start+5]) == "false" {
			return start + 5, true
		}
		return -1, false
	case 'n':
		if start+4 <= len(data) && string(data[start:start+4]) == "null" {
			return start + 4, true
		}
		return -1, false
	default:
		// JSON number
		pos := start
		if data[pos] == '-' {
			pos++
		}
		if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
			return -1, false
		}
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
		if pos < len(data) && data[pos] == '.' {
			pos++
			if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
				return -1, false
			}
			for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
				pos++
			}
		}
		if pos < len(data) && (data[pos] == 'e' || data[pos] == 'E') {
			pos++
			if pos < len(data) && (data[pos] == '+' || data[pos] == '-') {
				pos++
			}
			if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
				return -1, false
			}
			for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
				pos++
			}
		}
		return pos, true
	}
}

func skipJSONWhitespace(data []byte, pos int) int {
	for pos < len(data) {
		switch data[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}
