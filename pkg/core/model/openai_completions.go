package model

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// DefaultOpenAIBaseURL is the default OpenAI Chat Completions base URL when no BaseURL is configured.
const DefaultOpenAIBaseURL = "https://api.openai.com/v1"

const (
	defaultMaxTokensField       = "max_tokens"
	maxCompletionTokensField    = "max_completion_tokens"
	defaultReasoningEffortField = "reasoning_effort"
	openAIChatCompletionsPath   = "/chat/completions"
	openAIStreamChannelBuffer   = 16
	maxOpenAIStreamToolCalls    = 256
	maxOpenAIStreamToolArgBytes = DefaultMaxSSEEventBytes
)

var (
	defaultToolParametersSchema = json.RawMessage(`{"type":"object","properties":{}}`)
	reservedOpenAIRequestKeys   = map[string]struct{}{
		"model": {}, "messages": {}, "stream": {}, "stream_options": {},
		"tools": {}, "temperature": {}, "stop": {}, "store": {},
		"max_tokens": {}, "max_completion_tokens": {},
	}
	anthropicThinkingBudgets = map[ThinkingLevel]int{
		ThinkingLevelLow: 1024, ThinkingLevelMedium: 4096, ThinkingLevelHigh: 16384,
		ThinkingLevelXHigh: 24576, ThinkingLevelMax: 32768, ThinkingLevelUltra: 65536,
	}
)

// OpenAICompletionsConfig configures an OpenAICompletionsProvider.
type OpenAICompletionsConfig struct {
	Name         string
	BaseURL      string
	Auth         AuthProvider
	Compat       *CompatConfig
	StreamConfig StreamClientConfig
}

// OpenAICompletionsProvider streams completions over WireAPIOpenAICompletions (POST /chat/completions).
//
// CompatConfig defaults when omitted: SupportsStore=false (emits "store":false only when true),
// SupportsDeveloperRole=false ("system"), SupportsUsageInStreaming=true (stream_options.include_usage=true),
// SupportsReasoningEffort=true, MaxTokensField="max_tokens", ReasoningEffortField="reasoning_effort",
// ThinkingFormat="openai" (also supports "openrouter", "anthropic", "zai", "qwen", "none"/"disabled").
type OpenAICompletionsProvider struct {
	name, baseURL   string
	auth            AuthProvider
	compat          *CompatConfig
	streamCfg       StreamClientConfig
	maxToolCalls    int
	maxToolArgBytes int
	onStreamExit    func()
}

// NewOpenAICompletionsProvider constructs a streaming OpenAICompletionsProvider.
func NewOpenAICompletionsProvider(cfg OpenAICompletionsConfig) *OpenAICompletionsProvider {
	return &OpenAICompletionsProvider{
		name:      cmp.Or(strings.TrimSpace(cfg.Name), string(WireAPIOpenAICompletions)),
		baseURL:   strings.TrimSpace(cfg.BaseURL),
		auth:      cfg.Auth,
		compat:    cfg.Compat.Clone(),
		streamCfg: cfg.StreamConfig,
	}
}

// Name returns the configured provider name (defaults to "openai-completions").
func (p *OpenAICompletionsProvider) Name() string {
	if p == nil || strings.TrimSpace(p.name) == "" {
		return string(WireAPIOpenAICompletions)
	}
	return p.name
}

// Stream sends a streaming OpenAI Chat Completions request and emits Canonical IR StreamEvents.
func (p *OpenAICompletionsProvider) Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name := p.Name()
	if err := ctx.Err(); err != nil {
		return nil, classifyTransportError(name, WireAPIOpenAICompletions, "stream request canceled", err)
	}
	switch {
	case p == nil:
		return nil, invalidOpenAIInput(name, "openai-completions provider is nil")
	case req == nil:
		return nil, invalidOpenAIInput(name, "generate request is nil")
	case strings.TrimSpace(req.Model.Model) == "":
		return nil, invalidOpenAIInput(name, "model id is required")
	case req.Model.WireAPI != WireAPIOpenAICompletions:
		return nil, &ProviderError{Kind: ProviderErrorInvalidInput, Provider: name, WireAPI: req.Model.WireAPI,
			Message: fmt.Sprintf("unsupported wire_api %q for openai-completions adapter", req.Model.WireAPI)}
	case req.MaxTokens < 0:
		return nil, invalidOpenAIInput(name, "max_tokens must be >= 0")
	case req.Temperature != nil && (math.IsNaN(*req.Temperature) || math.IsInf(*req.Temperature, 0)):
		return nil, invalidOpenAIInput(name, "temperature must be finite")
	}

	spec := req.Model.Clone()
	compat := mergeCompatConfig(p.compat, spec.Compat)
	endpointURL, err := buildOpenAICompletionsURL(name, spec.BaseURL, p.baseURL)
	if err != nil {
		return nil, err
	}
	var headers map[string]string
	if compat != nil {
		headers = compat.Headers
	}
	if endpointURL.Scheme == "http" && !p.streamCfg.AllowInsecureHTTP && !isLoopbackHost(endpointURL.Hostname()) && hasSensitiveHeaders(headers) {
		return nil, invalidOpenAIInput(name, "refusing to send sensitive headers over plaintext http to non-loopback host (set AllowInsecureHTTP to override)")
	}
	body, err := buildOpenAICompletionsBody(name, req, spec, TransformMessages(req.Messages, spec), compat)
	if err != nil {
		return nil, err
	}
	stream, err := OpenSSEStream(ctx, p.streamCfg, HTTPStreamRequest{
		Provider: name, Method: http.MethodPost, URL: endpointURL.String(), WireAPI: WireAPIOpenAICompletions,
		Model: spec.Model, Purpose: usagePurposeFromMetadata(req.Metadata), Metadata: req.Metadata,
		Headers: headers, Body: body, Auth: p.auth,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return nil, classifyTransportError(name, WireAPIOpenAICompletions, "stream request canceled", ctxErr)
		}
		return nil, err
	}
	ch := make(chan StreamEvent, openAIStreamChannelBuffer)
	maxCalls := cmp.Or(p.maxToolCalls, maxOpenAIStreamToolCalls)
	maxArgBytes := cmp.Or(p.maxToolArgBytes, maxOpenAIStreamToolArgBytes)
	onExit := p.onStreamExit
	go func() {
		defer func() {
			_ = stream.Close()
			close(ch)
			if onExit != nil {
				onExit()
			}
		}()
		(&openAIStreamState{
			ctx: ctx, ch: ch, provider: name, tools: map[int]*openAIToolCallState{},
			lastToolIdx: -1, maxToolCalls: maxCalls, maxToolArgBytes: maxArgBytes,
		}).run(stream)
	}()
	return ch, nil
}

func invalidOpenAIInput(provider, msg string) *ProviderError {
	return &ProviderError{Kind: ProviderErrorInvalidInput, Provider: provider, WireAPI: WireAPIOpenAICompletions, Message: msg}
}

func hasSensitiveHeaders(headers map[string]string) bool {
	for k, v := range headers {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if isSensitiveHeaderKey(k) || looksLikeSecretValue(v, nil) {
			return true
		}
	}
	return false
}

func buildOpenAICompletionsURL(provider, specBaseURL, defaultBaseURL string) (*url.URL, error) {
	raw := cmp.Or(strings.TrimSpace(specBaseURL), strings.TrimSpace(defaultBaseURL), DefaultOpenAIBaseURL)
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, invalidOpenAIInput(provider, "expected valid http(s) base_url without userinfo")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.RawPath != "" {
		u.RawPath = strings.TrimRight(u.RawPath, "/")
	}
	if !strings.HasSuffix(u.EscapedPath(), openAIChatCompletionsPath) {
		u.Path += openAIChatCompletionsPath
		if u.RawPath != "" {
			u.RawPath += openAIChatCompletionsPath
		}
	}
	return u, nil
}

func buildOpenAICompletionsBody(provider string, req *GenerateRequest, spec ModelSpec, msgs []Message, compat *CompatConfig) ([]byte, error) {
	maxTokensField := defaultMaxTokensField
	if compat != nil && strings.TrimSpace(compat.MaxTokensField) != "" {
		if f := strings.TrimSpace(compat.MaxTokensField); f == defaultMaxTokensField || f == maxCompletionTokensField {
			maxTokensField = f
		} else {
			return nil, invalidOpenAIInput(provider, fmt.Sprintf("unsupported compat max_tokens_field %q", f))
		}
	}
	useDevRole := compat != nil && compat.SupportsDeveloperRole != nil && *compat.SupportsDeveloperRole
	payload := map[string]any{"model": spec.Model, "stream": true, "messages": encodeOpenAIMessages(req.System, useDevRole, msgs)}
	if compat == nil || compat.SupportsUsageInStreaming == nil || *compat.SupportsUsageInStreaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if compat != nil && compat.SupportsStore != nil && *compat.SupportsStore {
		payload["store"] = false
	}
	if req.MaxTokens > 0 {
		payload[maxTokensField] = req.MaxTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if len(req.StopSequences) > 0 {
		payload["stop"] = req.StopSequences
	}
	if len(req.Tools) > 0 {
		tools, err := encodeOpenAITools(provider, req.Tools)
		if err != nil {
			return nil, err
		}
		payload["tools"] = tools
	}
	if err := applyOpenAIThinking(provider, payload, spec, req.ThinkingLevel, compat); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, &ProviderError{Kind: ProviderErrorInvalidInput, Provider: provider, WireAPI: WireAPIOpenAICompletions, Message: "marshal request body", Err: err}
	}
	return raw, nil
}

func applyOpenAIThinking(provider string, payload map[string]any, spec ModelSpec, desired ThinkingLevel, compat *CompatConfig) error {
	if compat != nil && compat.SupportsReasoningEffort != nil && !*compat.SupportsReasoningEffort {
		return nil
	}
	format, effortField := "openai", defaultReasoningEffortField
	if compat != nil {
		format = cmp.Or(strings.ToLower(strings.TrimSpace(compat.ThinkingFormat)), format)
		if f := strings.TrimSpace(compat.ReasoningEffortField); f != "" {
			if _, reserved := reservedOpenAIRequestKeys[f]; reserved {
				return invalidOpenAIInput(provider, fmt.Sprintf("invalid compat reasoning_effort_field %q", f))
			}
			effortField = f
		}
	}
	effective := desired
	if effective == "" && spec.DefaultThinking.IsValid() {
		effective = spec.DefaultThinking
	}
	clamped, mappedParam, hasParam := ResolveThinkingParam(spec, desired)
	param := strings.TrimSpace(mappedParam)
	active := spec.Reasoning && clamped != ThinkingLevelOff && hasParam && param != ""
	explicitOff := spec.Reasoning && clamped == ThinkingLevelOff && effective.IsValid()
	offParam := explicitOff && hasParam && param != "" && !strings.EqualFold(param, "off")

	switch format {
	case "none", "disabled":
	case "openai":
		if active || offParam {
			payload[effortField] = param
		}
	case "openrouter":
		if active || offParam {
			payload["reasoning"] = map[string]any{"effort": param}
		} else if explicitOff {
			payload["reasoning"] = map[string]any{"enabled": false}
		}
	case "anthropic", "zai":
		if active {
			t := map[string]any{"type": "enabled"}
			if format == "anthropic" {
				budget := max(anthropicThinkingBudgets[clamped], 1024)
				if n, err := strconv.Atoi(param); err == nil && n > 0 {
					budget = n
				}
				t["budget_tokens"] = budget
			}
			payload["thinking"] = t
		} else if explicitOff {
			payload["thinking"] = map[string]any{"type": "disabled"}
		}
	case "qwen":
		if active || explicitOff {
			payload["enable_thinking"] = active
		}
	default:
		return invalidOpenAIInput(provider, fmt.Sprintf("unsupported compat thinking_format %q", format))
	}
	return nil
}

func encodeOpenAITools(provider string, tools []ToolDefinition) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(tools))
	for i, t := range tools {
		if strings.TrimSpace(t.Name) == "" {
			return nil, invalidOpenAIInput(provider, fmt.Sprintf("tools[%d] name is required", i))
		}
		params := defaultToolParametersSchema
		if trimmed := bytes.TrimSpace(t.Parameters); len(trimmed) > 0 {
			if !json.Valid(trimmed) {
				return nil, invalidOpenAIInput(provider, fmt.Sprintf("tools[%d] (%s) parameters must be valid JSON", i, t.Name))
			}
			params = trimmed
		}
		fn := map[string]any{"name": t.Name, "parameters": params}
		if t.Description != "" {
			fn["description"] = t.Description
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, nil
}

func encodeOpenAIMessages(system string, useDevRole bool, msgs []Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs)+1)
	if system != "" {
		role := "system"
		if useDevRole {
			role = "developer"
		}
		out = append(out, map[string]any{"role": role, "content": system})
	}
	for _, m := range msgs {
		switch m.Role {
		case RoleUser:
			out = append(out, encodeOpenAIUserMessage(m.Content))
		case RoleAssistant:
			if encoded, ok := encodeOpenAIAssistantMessage(m.Content); ok {
				out = append(out, encoded)
			}
		case RoleToolResult:
			for _, b := range m.Content {
				if b.Type != BlockTypeToolResult {
					continue
				}
				content := b.ToolOutput
				if content == "" && b.IsError {
					content = "Error"
				}
				out = append(out, map[string]any{"role": "tool", "tool_call_id": b.ToolUseID, "content": content})
			}
		}
	}
	return out
}

func encodeOpenAIUserMessage(blocks []ContentBlock) map[string]any {
	var texts []string
	var parts []map[string]any
	hasMedia := false
	for _, b := range blocks {
		if b.Type == BlockTypeText {
			texts = append(texts, b.Text)
			parts = append(parts, map[string]any{"type": "text", "text": b.Text})
		} else if b.Type == BlockTypeMedia && b.Media != nil {
			u := b.Media.URL
			if u == "" && len(b.Media.Data) > 0 {
				u = "data:" + cmp.Or(b.Media.MIME, "application/octet-stream") + ";base64," + base64.StdEncoding.EncodeToString(b.Media.Data)
			}
			if u != "" {
				hasMedia = true
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
			}
		}
	}
	if hasMedia {
		return map[string]any{"role": "user", "content": parts}
	}
	return map[string]any{"role": "user", "content": strings.Join(texts, "\n")}
}

func encodeOpenAIAssistantMessage(blocks []ContentBlock) (map[string]any, bool) {
	var text, reasoning strings.Builder
	var toolCalls []map[string]any
	for _, b := range blocks {
		switch b.Type {
		case BlockTypeText:
			text.WriteString(b.Text)
		case BlockTypeThinking:
			reasoning.WriteString(b.Text)
		case BlockTypeToolUse:
			args := cmp.Or(string(bytes.TrimSpace(b.ToolInput)), "{}")
			toolCalls = append(toolCalls, map[string]any{
				"id": b.ToolUseID, "type": "function",
				"function": map[string]any{"name": b.ToolName, "arguments": args},
			})
		}
	}
	if text.Len() == 0 && reasoning.Len() == 0 && len(toolCalls) == 0 {
		return nil, false
	}
	msg := map[string]any{"role": "assistant"}
	if text.Len() > 0 || len(toolCalls) == 0 {
		msg["content"] = text.String()
	}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	return msg, true
}

type openAIStreamChoice struct {
	Index        int    `json:"index"`
	FinishReason string `json:"finish_reason"`
	Delta        struct {
		Content          string                 `json:"content"`
		ReasoningContent string                 `json:"reasoning_content"`
		Reasoning        string                 `json:"reasoning"`
		ReasoningText    string                 `json:"reasoning_text"`
		ToolCalls        []openAIStreamToolCall `json:"tool_calls"`
		FunctionCall     *struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function_call"`
	} `json:"delta"`
}

type openAIStreamChunk struct {
	Choices []openAIStreamChoice `json:"choices"`
	Usage   *openAIStreamUsage   `json:"usage"`
	Error   json.RawMessage      `json:"error"`
}

type openAIStreamToolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIStreamUsage struct {
	PromptTokens         int64  `json:"prompt_tokens"`
	CompletionTokens     int64  `json:"completion_tokens"`
	PromptCacheHitTokens *int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type openAIToolCallState struct {
	id, name string
	args     strings.Builder
	started  bool
}

type openAIStreamState struct {
	ctx                                  context.Context
	ch                                   chan<- StreamEvent
	provider, finishReason               string
	tools                                map[int]*openAIToolCallState
	lastToolIdx, emittedTools            int
	totalToolArgBytes                    int
	maxToolCalls, maxToolArgBytes        int
	toolsFinalized, sawAnyChunk, sawDone bool
}

func (st *openAIStreamState) emit(ev StreamEvent) bool {
	if st.ctx.Err() != nil {
		return false
	}
	select {
	case <-st.ctx.Done():
		return false
	case st.ch <- ev:
		return true
	}
}

func (st *openAIStreamState) fail(kind ProviderErrorKind, msg string, err error, retryable bool) {
	pe := &ProviderError{Kind: kind, Provider: st.provider, WireAPI: WireAPIOpenAICompletions, Message: msg, Err: err, Retryable: retryable}
	st.emit(StreamEvent{Type: StreamEventError, Error: pe.Error(), Err: pe})
}

func (st *openAIStreamState) run(stream *SSEStream) {
	for {
		sseEv, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if st.ctx.Err() == nil {
				st.emit(StreamEvent{Type: StreamEventError, Error: err.Error(), Err: err})
			}
			return
		}
		data := strings.TrimSpace(sseEv.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			st.sawDone = true
			break
		}
		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			st.fail(ProviderErrorStream, "decode SSE chunk", err, false)
			return
		}
		if trimmed := bytes.TrimSpace(chunk.Error); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			pe := classifyOpenAIInlineError(st.provider, trimmed)
			st.emit(StreamEvent{Type: StreamEventError, Error: pe.Error(), Err: pe})
			return
		}
		st.sawAnyChunk = true
		if c, ok := selectOpenAIPrimaryChoice(chunk.Choices); ok {
			if r := cmp.Or(c.Delta.ReasoningContent, c.Delta.Reasoning, c.Delta.ReasoningText); r != "" && !st.emit(StreamEvent{Type: StreamEventThinkingDelta, Delta: r}) {
				return
			}
			if c.Delta.Content != "" && !st.emit(StreamEvent{Type: StreamEventTextDelta, Delta: c.Delta.Content}) {
				return
			}
			toolDeltas := c.Delta.ToolCalls
			if len(toolDeltas) == 0 && c.Delta.FunctionCall != nil {
				zero := 0
				tc := openAIStreamToolCall{Index: &zero}
				tc.Function.Name = c.Delta.FunctionCall.Name
				tc.Function.Arguments = c.Delta.FunctionCall.Arguments
				toolDeltas = []openAIStreamToolCall{tc}
			}
			if !st.processToolCalls(toolDeltas) {
				return
			}
			if normReason := strings.ToLower(strings.TrimSpace(c.FinishReason)); normReason != "" {
				if st.finishReason != "" && st.finishReason != normReason {
					st.fail(ProviderErrorStream, fmt.Sprintf("conflicting finish_reason %q after %q", normReason, st.finishReason), nil, false)
					return
				}
				st.finishReason = normReason
				if !st.flushTools(allowIncompleteToolCall(mapOpenAIFinishReason(st.finishReason, len(st.tools) > 0))) {
					return
				}
			}
		}
		if chunk.Usage != nil && !st.emit(StreamEvent{Type: StreamEventUsage, Usage: normalizeOpenAIUsage(chunk.Usage)}) {
			return
		}
	}
	if st.ctx.Err() != nil {
		return
	}
	if !st.sawDone && st.finishReason == "" {
		kind, retryable := ProviderErrorStream, false
		if !st.sawAnyChunk {
			kind, retryable = ProviderErrorNetwork, true
		}
		st.fail(kind, "unexpected EOF before stream completion", nil, retryable)
		return
	}
	stopReason := mapOpenAIFinishReason(st.finishReason, len(st.tools) > 0)
	if !st.flushTools(allowIncompleteToolCall(stopReason)) {
		return
	}
	if stopReason == StopReasonToolUse && st.emittedTools == 0 {
		st.fail(ProviderErrorStream, fmt.Sprintf("finish_reason %q without any tool call", st.finishReason), nil, false)
		return
	}
	st.emit(StreamEvent{Type: StreamEventDone, StopReason: stopReason})
}

func selectOpenAIPrimaryChoice(choices []openAIStreamChoice) (openAIStreamChoice, bool) {
	for i := range choices {
		if choices[i].Index == 0 {
			return choices[i], true
		}
	}
	return openAIStreamChoice{}, false
}

func allowIncompleteToolCall(reason StopReason) bool {
	return reason == StopReasonLength || reason == StopReasonAborted || reason == StopReasonError
}

func (st *openAIStreamState) startToolCall(call *openAIToolCallState) bool {
	if !st.emit(StreamEvent{Type: StreamEventToolUseStart, ToolUseID: call.id, ToolName: call.name}) {
		return false
	}
	call.started = true
	return call.args.Len() == 0 || st.emit(StreamEvent{Type: StreamEventToolUseDelta, ToolUseID: call.id, Delta: call.args.String()})
}

func (st *openAIStreamState) processToolCalls(deltas []openAIStreamToolCall) bool {
	if len(deltas) == 0 {
		return true
	}
	if st.toolsFinalized {
		st.fail(ProviderErrorStream, "unexpected tool call delta after stream finish", nil, false)
		return false
	}
	for _, tc := range deltas {
		idx := st.lastToolIdx
		switch {
		case tc.Index != nil:
			if *tc.Index < 0 {
				st.fail(ProviderErrorStream, fmt.Sprintf("negative tool call index %d", *tc.Index), nil, false)
				return false
			}
			idx = *tc.Index
		case idx < 0:
			idx = 0
		case tc.ID != "" && st.tools[idx] != nil && st.tools[idx].id != "" && st.tools[idx].id != tc.ID:
			idx++
		}
		st.lastToolIdx = idx
		call := st.tools[idx]
		if call == nil {
			if len(st.tools) >= st.maxToolCalls {
				st.fail(ProviderErrorStream, fmt.Sprintf("tool call count exceeded limit %d", st.maxToolCalls), nil, false)
				return false
			}
			call = &openAIToolCallState{}
			st.tools[idx] = call
		}
		call.id, call.name = cmp.Or(call.id, tc.ID), cmp.Or(call.name, tc.Function.Name)
		if !call.started && call.id != "" && call.name != "" && !st.startToolCall(call) {
			return false
		}
		if tc.Function.Arguments != "" {
			if st.totalToolArgBytes+len(tc.Function.Arguments) > st.maxToolArgBytes {
				st.fail(ProviderErrorStream, fmt.Sprintf("tool call arguments exceeded limit %d bytes", st.maxToolArgBytes), nil, false)
				return false
			}
			st.totalToolArgBytes += len(tc.Function.Arguments)
			call.args.WriteString(tc.Function.Arguments)
			if call.started && !st.emit(StreamEvent{Type: StreamEventToolUseDelta, ToolUseID: call.id, Delta: tc.Function.Arguments}) {
				return false
			}
		}
	}
	return true
}

func (st *openAIStreamState) flushTools(allowIncomplete bool) bool {
	if st.toolsFinalized {
		return true
	}
	st.toolsFinalized = true
	if len(st.tools) == 0 {
		return true
	}
	usedIDs := make(map[string]struct{}, len(st.tools))
	for _, call := range st.tools {
		if call.id != "" {
			usedIDs[call.id] = struct{}{}
		}
	}
	for _, idx := range slices.Sorted(maps.Keys(st.tools)) {
		call := st.tools[idx]
		if !call.started {
			if call.name == "" {
				if allowIncomplete {
					continue
				}
				st.fail(ProviderErrorStream, fmt.Sprintf("tool call at index %d missing function name", idx), nil, false)
				return false
			}
			if call.id == "" {
				call.id = allocateOpenAIFallbackToolID(idx, usedIDs)
			}
			if !st.startToolCall(call) {
				return false
			}
		}
		rawArgs := strings.TrimSpace(call.args.String())
		input := json.RawMessage("{}")
		switch {
		case rawArgs == "", allowIncomplete && !json.Valid([]byte(rawArgs)):
			// Preserve valid JSON and upstream terminal StopReason (e.g. StopReasonLength zero-execution, Issue #5 §3.2 #1).
		case json.Valid([]byte(rawArgs)):
			input = json.RawMessage(rawArgs)
		default:
			st.fail(ProviderErrorStream, fmt.Sprintf("invalid JSON arguments for tool %q", call.name), nil, false)
			return false
		}
		if !st.emit(StreamEvent{Type: StreamEventToolUseEnd, ToolUseID: call.id, ToolName: call.name, ToolInput: input}) {
			return false
		}
		st.emittedTools++
	}
	return true
}

func allocateOpenAIFallbackToolID(idx int, used map[string]struct{}) string {
	candidate := fmt.Sprintf("call_%d", idx)
	if _, exists := used[candidate]; !exists {
		used[candidate] = struct{}{}
		return candidate
	}
	for suffix := 1; ; suffix++ {
		candidate = fmt.Sprintf("call_%d_%d", idx, suffix)
		if _, exists := used[candidate]; !exists {
			used[candidate] = struct{}{}
			return candidate
		}
	}
}

func normalizeOpenAIUsage(u *openAIStreamUsage) *Usage {
	cacheRead := u.PromptCacheHitTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
		cacheRead = u.PromptTokensDetails.CachedTokens
	}
	var reasoning int64
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens != nil {
		reasoning = *u.CompletionTokensDetails.ReasoningTokens
	}
	return NormalizeUsage(RawUsage{
		InputTokens: u.PromptTokens, CacheReadTokens: cacheRead,
		OutputTokens: u.CompletionTokens, ReasoningTokens: reasoning,
		InputIncludesCache: true, OutputIncludesReasoning: true,
	})
}

func mapOpenAIFinishReason(reason string, hasToolCalls bool) StopReason {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens":
		return StopReasonLength
	case "tool_calls", "function_call":
		return StopReasonToolUse
	case "content_filter", "error":
		return StopReasonError
	case "aborted", "canceled", "cancelled":
		return StopReasonAborted
	default:
		if hasToolCalls {
			return StopReasonToolUse
		}
		return StopReasonStop
	}
}

func classifyOpenAIInlineError(provider string, rawErr json.RawMessage) *ProviderError {
	wrapped := append(append([]byte(`{"error":`), rawErr...), '}')
	var obj struct {
		Type string `json:"type"`
		Code any    `json:"code"`
	}
	_ = json.Unmarshal(rawErr, &obj)
	codeStr := strings.ToLower(strings.TrimSpace(fmt.Sprint(obj.Code)))
	typeStr := strings.ToLower(strings.TrimSpace(obj.Type))
	if status, err := strconv.Atoi(codeStr); err == nil && status >= 400 && status < 600 {
		return ClassifyHTTPStatusError(provider, WireAPIOpenAICompletions, status, nil, wrapped)
	}
	pe := &ProviderError{Kind: ProviderErrorStream, Provider: provider, WireAPI: WireAPIOpenAICompletions, Message: summarizeProviderErrorBody(http.StatusBadGateway, wrapped)}
	switch {
	case strings.Contains(codeStr, "rate_limit") || strings.Contains(typeStr, "rate_limit"):
		pe.Kind, pe.StatusCode, pe.Retryable = ProviderErrorRateLimited, http.StatusTooManyRequests, true
	case strings.Contains(codeStr, "invalid_api_key") || strings.Contains(typeStr, "authentication"):
		pe.Kind = ProviderErrorAuth
	case strings.Contains(typeStr, "invalid_request"):
		pe.Kind = ProviderErrorBadRequest
	case strings.Contains(typeStr, "server_error") || strings.Contains(typeStr, "overloaded"):
		pe.Kind, pe.Retryable = ProviderErrorUpstream, true
	}
	return pe
}
