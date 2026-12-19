package model

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	// DefaultAnthropicBaseURL is the default Anthropic API base endpoint used when ModelSpec.BaseURL is empty.
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	// DefaultAnthropicVersion is the default anthropic-version header sent on Anthropic Messages requests.
	DefaultAnthropicVersion = anthropicDefaultVersion
	// DefaultAnthropicMaxTokens is the fallback max_tokens used when neither request nor ModelSpec specifies one.
	DefaultAnthropicMaxTokens = defaultUnknownMaxOutput

	defaultAnthropicProviderName = "anthropic"
	minAnthropicThinkingBudget   = 1024
	maxAnthropicActiveBlocks     = 256
)

var anthropicMessagesThinkingBudgets = map[string]int{
	"low": 2048, "medium": 8192, "high": 16384, "xhigh": 24576, "max": 32768, "ultra": 32768,
}

var anthropicAdaptiveEfforts = map[string]string{
	"low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "max", "ultra": "max",
}

// AnthropicOption configures an AnthropicMessagesProvider.
type AnthropicOption func(*AnthropicMessagesProvider)

// WithAnthropicName overrides the provider name reported by Name() and error diagnostics.
func WithAnthropicName(name string) AnthropicOption {
	return func(p *AnthropicMessagesProvider) {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			p.name = trimmed
		}
	}
}

// WithAnthropicBaseURL sets the fallback base URL used when GenerateRequest.Model.BaseURL is empty.
func WithAnthropicBaseURL(baseURL string) AnthropicOption {
	return func(p *AnthropicMessagesProvider) { p.baseURL = strings.TrimSpace(baseURL) }
}

// WithAnthropicVersion sets the default anthropic-version header value (defaults to DefaultAnthropicVersion).
func WithAnthropicVersion(version string) AnthropicOption {
	return func(p *AnthropicMessagesProvider) {
		if trimmed := strings.TrimSpace(version); trimmed != "" {
			p.version = trimmed
		}
	}
}

// WithAnthropicAuth sets the AuthProvider applied to outbound Anthropic HTTP requests.
func WithAnthropicAuth(auth AuthProvider) AnthropicOption {
	return func(p *AnthropicMessagesProvider) { p.auth = auth }
}

// WithAnthropicHTTPClient sets the underlying *http.Client used by OpenSSEStream.
func WithAnthropicHTTPClient(client *http.Client) AnthropicOption {
	return func(p *AnthropicMessagesProvider) { p.streamCfg.HTTPClient = client }
}

// WithAnthropicStreamConfig configures streaming transport timeouts, SSE limits, and HTTP client options.
func WithAnthropicStreamConfig(cfg StreamClientConfig) AnthropicOption {
	return func(p *AnthropicMessagesProvider) { p.streamCfg = cfg }
}

// WithAnthropicHeaders sets default extra HTTP headers merged before per-model Compat.Headers.
func WithAnthropicHeaders(headers map[string]string) AnthropicOption {
	return func(p *AnthropicMessagesProvider) {
		if len(headers) > 0 {
			p.headers = cloneMap(headers)
		}
	}
}

// AnthropicMessagesProvider implements Provider for the Anthropic Messages streaming SSE protocol.
type AnthropicMessagesProvider struct {
	name, baseURL, version string
	auth                   AuthProvider
	headers                map[string]string
	streamCfg              StreamClientConfig
}

// NewAnthropicMessagesProvider constructs a streaming Provider for WireAPIAnthropicMessages.
func NewAnthropicMessagesProvider(opts ...AnthropicOption) *AnthropicMessagesProvider {
	p := &AnthropicMessagesProvider{
		name:    defaultAnthropicProviderName,
		baseURL: DefaultAnthropicBaseURL,
		version: DefaultAnthropicVersion,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// Name returns the configured provider identifier (defaults to "anthropic").
func (p *AnthropicMessagesProvider) Name() string {
	if p == nil || strings.TrimSpace(p.name) == "" {
		return defaultAnthropicProviderName
	}
	return p.name
}

// Stream translates req via TransformMessages, invokes the Anthropic Messages SSE endpoint,
// and emits normalized Canonical IR StreamEvents until completion, error, or ctx cancellation.
func (p *AnthropicMessagesProvider) Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provName := p.providerLabel(req)
	if err := ctx.Err(); err != nil {
		return nil, classifyTransportError(provName, WireAPIAnthropicMessages, "stream request canceled", err)
	}
	invalid := func(wire WireAPI, msg string, cause error) error {
		return &ProviderError{Kind: ProviderErrorInvalidInput, Provider: provName, WireAPI: wire, Message: msg, Err: cause}
	}
	if p == nil || req == nil {
		return nil, invalid(WireAPIAnthropicMessages, "generate request is nil", nil)
	}
	if req.Model.WireAPI != "" && req.Model.WireAPI != WireAPIAnthropicMessages {
		return nil, invalid(req.Model.WireAPI, fmt.Sprintf("expected wire_api %q, got %q", WireAPIAnthropicMessages, req.Model.WireAPI), nil)
	}
	if strings.TrimSpace(req.Model.Model) == "" {
		return nil, invalid(WireAPIAnthropicMessages, "model id is required", nil)
	}
	endpointURL, err := buildAnthropicMessagesURL(firstNonEmpty(req.Model.BaseURL, p.baseURL, DefaultAnthropicBaseURL))
	if err != nil {
		return nil, invalid(WireAPIAnthropicMessages, "invalid base_url", err)
	}
	body, err := buildAnthropicRequestBody(req)
	if err != nil {
		return nil, invalid(WireAPIAnthropicMessages, "build anthropic request", err)
	}

	headers := buildAnthropicHeaders(p.headers, req.Model.Compat, firstNonEmpty(p.version, DefaultAnthropicVersion))
	stream, err := OpenSSEStream(ctx, p.streamCfg, HTTPStreamRequest{
		Provider: provName, Method: http.MethodPost, URL: endpointURL,
		WireAPI: WireAPIAnthropicMessages, Model: req.Model.Model,
		Purpose: usagePurposeFromMetadata(req.Metadata), Metadata: req.Metadata,
		Headers: headers, Body: body, Auth: p.auth,
	})
	if err != nil {
		return nil, err
	}
	maxBufBytes := p.streamCfg.MaxSSEEventBytes
	if maxBufBytes <= 0 {
		maxBufBytes = DefaultMaxSSEEventBytes
	}
	ch := make(chan StreamEvent, 16)
	go consumeAnthropicStream(ctx, provName, stream, maxBufBytes, ch)
	return ch, nil
}

func (p *AnthropicMessagesProvider) providerLabel(req *GenerateRequest) string {
	if req != nil && strings.TrimSpace(req.Model.Provider) != "" {
		return strings.TrimSpace(req.Model.Provider)
	}
	return p.Name()
}

func buildAnthropicMessagesURL(rawBaseURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return "", errors.New("malformed base_url")
	}
	if u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("expected valid http(s) URL without userinfo")
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	cp := *u
	switch {
	case strings.HasSuffix(cleanPath, "/messages"):
		cp.Path = cleanPath
	case hasVersionPathSuffix(cleanPath):
		cp.Path = cleanPath + "/messages"
	default:
		cp.Path = cleanPath + "/v1/messages"
	}
	return cp.String(), nil
}

func buildAnthropicHeaders(baseHeaders map[string]string, compat *CompatConfig, version string) map[string]string {
	out := map[string]string{http.CanonicalHeaderKey(anthropicVersionHeaderKey): version}
	apply := func(src map[string]string) {
		for k, v := range src {
			if strings.TrimSpace(k) != "" {
				out[http.CanonicalHeaderKey(k)] = v
			}
		}
	}
	apply(baseHeaders)
	if compat != nil {
		apply(compat.Headers)
	}
	return out
}

type anthropicMessageRequest struct {
	Model         string                   `json:"model"`
	System        string                   `json:"system,omitempty"`
	Messages      []anthropicWireMessage   `json:"messages"`
	Tools         []anthropicWireTool      `json:"tools,omitempty"`
	Thinking      *anthropicThinkingConfig `json:"thinking,omitempty"`
	OutputConfig  *anthropicOutputConfig   `json:"output_config,omitempty"`
	MaxTokens     int                      `json:"max_tokens"`
	Temperature   *float64                 `json:"temperature,omitempty"`
	StopSequences []string                 `json:"stop_sequences,omitempty"`
	Stream        bool                     `json:"stream"`
}

type anthropicThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type anthropicWireMessage struct {
	Role    string                `json:"role"`
	Content []anthropicContentOut `json:"content"`
}

type anthropicContentOut struct {
	Type      string             `json:"type"`
	Text      string             `json:"text,omitempty"`
	Thinking  *string            `json:"thinking,omitempty"`
	Signature string             `json:"signature,omitempty"`
	Data      string             `json:"data,omitempty"`
	ID        string             `json:"id,omitempty"`
	Name      string             `json:"name,omitempty"`
	Input     json.RawMessage    `json:"input,omitempty"`
	ToolUseID string             `json:"tool_use_id,omitempty"`
	Content   *string            `json:"content,omitempty"`
	IsError   bool               `json:"is_error,omitempty"`
	Source    *anthropicMediaOut `json:"source,omitempty"`
}

type anthropicMediaOut struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicWireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func buildAnthropicRequestBody(req *GenerateRequest) ([]byte, error) {
	targetModel := req.Model
	if targetModel.WireAPI == "" {
		targetModel.WireAPI = WireAPIAnthropicMessages
	}
	wireMsgs, err := encodeAnthropicMessages(TransformMessages(req.Messages, targetModel))
	if err != nil {
		return nil, err
	}
	if len(wireMsgs) == 0 {
		return nil, errors.New("request contains no sendable messages")
	}
	tools, err := encodeAnthropicTools(req.Tools)
	if err != nil {
		return nil, err
	}
	maxTokens, hasLimit := resolveAnthropicMaxTokens(req)
	clamped, param, hasParam := ResolveThinkingParam(targetModel, req.ThinkingLevel)
	thinking, outputCfg, adjustedMaxTokens, err := resolveAnthropicThinking(targetModel.Model, clamped, param, hasParam, maxTokens, hasLimit)
	if err != nil {
		return nil, err
	}

	var temp *float64
	if req.Temperature != nil && (thinking == nil || *req.Temperature == 1) {
		// Anthropic rejects thinking requests when temperature is set to any value other than 1.
		temp = req.Temperature
	}
	return json.Marshal(anthropicMessageRequest{
		Model: targetModel.Model, System: req.System, Messages: wireMsgs, Tools: tools,
		Thinking: thinking, OutputConfig: outputCfg, MaxTokens: adjustedMaxTokens, Temperature: temp,
		StopSequences: cloneSlice(req.StopSequences), Stream: true,
	})
}

func resolveAnthropicMaxTokens(req *GenerateRequest) (int, bool) {
	if req.MaxTokens > 0 {
		return req.MaxTokens, true
	}
	if req.Model.MaxOutput > 0 {
		return req.Model.MaxOutput, true
	}
	return DefaultAnthropicMaxTokens, false
}

func isAdaptiveOnlyAnthropicModel(modelID string) bool {
	norm := normalizeModelMatchID(modelID)
	if !strings.Contains(norm, "claude") {
		return false
	}
	for _, marker := range []string{"opus-4-7", "opus-4.7", "4-7-opus", "4.7-opus"} {
		if strings.Contains(norm, marker) {
			return true
		}
	}
	return false
}

func resolveAnthropicThinking(modelID string, clamped ThinkingLevel, param string, hasParam bool, maxTokens int, hasLimit bool) (*anthropicThinkingConfig, *anthropicOutputConfig, int, error) {
	if clamped == ThinkingLevelOff || !hasParam {
		return nil, nil, maxTokens, nil
	}
	norm := strings.ToLower(strings.TrimSpace(param))
	switch norm {
	case "", "off", "none", "disabled", "0":
		return nil, nil, maxTokens, nil
	case "adaptive":
		return &anthropicThinkingConfig{Type: "adaptive"}, nil, maxTokens, nil
	}
	if suffix, ok := strings.CutPrefix(norm, "adaptive:"); ok {
		if effort, valid := anthropicAdaptiveEfforts[strings.TrimSpace(suffix)]; valid {
			return &anthropicThinkingConfig{Type: "adaptive"}, &anthropicOutputConfig{Effort: effort}, maxTokens, nil
		}
		return &anthropicThinkingConfig{Type: "adaptive"}, nil, maxTokens, nil
	}
	if isAdaptiveOnlyAnthropicModel(modelID) {
		if effort, ok := anthropicAdaptiveEfforts[norm]; ok {
			return &anthropicThinkingConfig{Type: "adaptive"}, &anthropicOutputConfig{Effort: effort}, maxTokens, nil
		}
	}
	var budget int
	if mapped, ok := anthropicMessagesThinkingBudgets[norm]; ok {
		budget = mapped
	} else if parsed, err := strconv.Atoi(norm); err == nil && parsed > 0 {
		budget = max(parsed, minAnthropicThinkingBudget)
	} else {
		return nil, nil, maxTokens, nil
	}
	if budget >= maxTokens {
		switch {
		case !hasLimit:
			if budget > math.MaxInt-DefaultAnthropicMaxTokens {
				return nil, nil, 0, errors.New("thinking budget exceeds maximum representable max_tokens")
			}
			maxTokens = budget + DefaultAnthropicMaxTokens
		case maxTokens > minAnthropicThinkingBudget:
			budget = max(minAnthropicThinkingBudget, maxTokens-minAnthropicThinkingBudget)
		default:
			return nil, nil, maxTokens, nil
		}
	}
	return &anthropicThinkingConfig{Type: "enabled", BudgetTokens: budget}, nil, maxTokens, nil
}

func encodeAnthropicMessages(msgs []Message) ([]anthropicWireMessage, error) {
	out := make([]anthropicWireMessage, 0, len(msgs))
	for i := range msgs {
		role := "user"
		if msgs[i].Role == RoleAssistant {
			role = "assistant"
		}
		blocks, err := encodeAnthropicBlocks(msgs[i].Role, msgs[i].Content)
		if err != nil {
			return nil, err
		}
		if len(blocks) == 0 {
			continue
		}
		if len(out) > 0 && out[len(out)-1].Role == role {
			out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			continue
		}
		out = append(out, anthropicWireMessage{Role: role, Content: blocks})
	}
	return out, nil
}

func encodeAnthropicBlocks(role Role, blocks []ContentBlock) ([]anthropicContentOut, error) {
	out := make([]anthropicContentOut, 0, len(blocks))
	for i := range blocks {
		b := blocks[i]
		switch b.Type {
		case BlockTypeText:
			if b.Text != "" {
				out = append(out, anthropicContentOut{Type: "text", Text: b.Text})
			}
		case BlockTypeThinking:
			if b.Signature != "" {
				txt := b.Text
				out = append(out, anthropicContentOut{Type: "thinking", Thinking: &txt, Signature: b.Signature})
			} else if strings.TrimSpace(b.Text) != "" {
				out = append(out, anthropicContentOut{Type: "text", Text: b.Text})
			}
		case BlockTypeRedactedThinking:
			if role == RoleAssistant && b.RedactedData != "" {
				out = append(out, anthropicContentOut{Type: "redacted_thinking", Data: b.RedactedData})
			}
		case BlockTypeToolUse:
			input, err := normalizeJSONObjectOrDefault(b.ToolInput, `{}`)
			if err != nil {
				return nil, fmt.Errorf("tool_use %q input: %w", b.ToolName, err)
			}
			out = append(out, anthropicContentOut{Type: "tool_use", ID: b.ToolUseID, Name: b.ToolName, Input: input})
		case BlockTypeToolResult:
			content := b.ToolOutput
			out = append(out, anthropicContentOut{Type: "tool_result", ToolUseID: b.ToolUseID, Content: &content, IsError: b.IsError})
		case BlockTypeMedia:
			if img, ok := encodeAnthropicMedia(b.Media); ok {
				out = append(out, img)
			}
		}
	}
	return out, nil
}

func encodeAnthropicMedia(m *Media) (anthropicContentOut, bool) {
	if m == nil {
		return anthropicContentOut{}, false
	}
	if len(m.Data) > 0 && strings.TrimSpace(m.MIME) != "" {
		return anthropicContentOut{Type: "image", Source: &anthropicMediaOut{Type: "base64", MediaType: m.MIME, Data: base64.StdEncoding.EncodeToString(m.Data)}}, true
	}
	if strings.TrimSpace(m.URL) != "" {
		return anthropicContentOut{Type: "image", Source: &anthropicMediaOut{Type: "url", URL: m.URL}}, true
	}
	return anthropicContentOut{}, false
}

func encodeAnthropicTools(tools []ToolDefinition) ([]anthropicWireTool, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out := make([]anthropicWireTool, 0, len(tools))
	for i := range tools {
		schema, err := normalizeJSONObjectOrDefault(tools[i].Parameters, `{"type":"object"}`)
		if err != nil {
			return nil, fmt.Errorf("tool %q schema: %w", tools[i].Name, err)
		}
		out = append(out, anthropicWireTool{Name: tools[i].Name, Description: tools[i].Description, InputSchema: schema})
	}
	return out, nil
}

func isJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' && json.Valid(trimmed)
}

func normalizeJSONObjectOrDefault(raw json.RawMessage, fallback string) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(fallback), nil
	}
	if !isJSONObject(trimmed) {
		return nil, errors.New("expected valid JSON object payload")
	}
	return cloneBytes(trimmed), nil
}

type anthropicSSEEnvelope struct {
	Type    string `json:"type"`
	Index   *int   `json:"index"`
	Message *struct {
		StopReason string             `json:"stop_reason"`
		Usage      *anthropicSSEUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		Data      string          `json:"data"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicSSEUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type anthropicSSEUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
}

type anthropicActiveBlock struct {
	kind, toolUseID, toolName string
	initialInput              json.RawMessage
	inputBuf, sigBuf          strings.Builder
}

type anthropicUsageAccumulator struct {
	seen                  bool
	input, output         int64
	cacheRead, cacheWrite *int64
}

func (a *anthropicUsageAccumulator) merge(u *anthropicSSEUsage) bool {
	if u == nil {
		return false
	}
	a.seen = true
	if u.InputTokens != nil {
		a.input = *u.InputTokens
	}
	if u.CacheReadInputTokens != nil {
		a.cacheRead = clonePtr(u.CacheReadInputTokens)
	}
	if u.CacheCreationInputTokens != nil {
		a.cacheWrite = clonePtr(u.CacheCreationInputTokens)
	}
	if u.OutputTokens != nil {
		a.output = *u.OutputTokens
	}
	return true
}

func (a *anthropicUsageAccumulator) toUsage() *Usage {
	if !a.seen {
		return nil
	}
	return NormalizeUsage(RawUsage{
		InputTokens: a.input, CacheReadTokens: a.cacheRead, CacheWriteTokens: a.cacheWrite,
		OutputTokens: a.output, InputIncludesCache: false, OutputIncludesReasoning: false,
	})
}

type anthropicStreamState struct {
	ctx                context.Context
	provider           string
	ch                 chan<- StreamEvent
	activeBlocks       map[int]*anthropicActiveBlock
	usage              anthropicUsageAccumulator
	stopReason         StopReason
	maxBufBytes        int
	bufferedBytes      int
	hasInvalidToolJSON bool
	sawMessageStop     bool
}

func consumeAnthropicStream(ctx context.Context, provider string, stream *SSEStream, maxBufBytes int, ch chan<- StreamEvent) {
	defer func() {
		_ = stream.Close()
		close(ch)
	}()
	if maxBufBytes <= 0 {
		maxBufBytes = DefaultMaxSSEEventBytes
	}
	state := &anthropicStreamState{
		ctx: ctx, provider: provider, ch: ch,
		activeBlocks: make(map[int]*anthropicActiveBlock), stopReason: StopReasonStop, maxBufBytes: maxBufBytes,
	}
	for {
		sseEv, err := stream.Next()
		if errors.Is(err, io.EOF) {
			if !state.sawMessageStop && ctx.Err() == nil {
				state.emitError(&ProviderError{
					Kind: ProviderErrorNetwork, Provider: provider, WireAPI: WireAPIAnthropicMessages,
					Retryable: true, Message: "stream closed before message_stop", Err: io.ErrUnexpectedEOF,
				})
			}
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				state.emitError(err)
			}
			return
		}
		if state.handleSSEEvent(sseEv) {
			return
		}
	}
}

func (s *anthropicStreamState) emit(ev StreamEvent) bool {
	select {
	case s.ch <- ev:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *anthropicStreamState) emitError(err error) {
	s.emit(StreamEvent{Type: StreamEventError, Error: err.Error(), Err: err})
}

func (s *anthropicStreamState) streamError(msg string, cause error) *ProviderError {
	return &ProviderError{Kind: ProviderErrorStream, Provider: s.provider, WireAPI: WireAPIAnthropicMessages, Message: msg, Err: cause}
}

func (s *anthropicStreamState) reserveBuffer(n int) bool {
	if n <= 0 {
		return true
	}
	if n > s.maxBufBytes-s.bufferedBytes {
		s.emitError(s.streamError(fmt.Sprintf("stream buffered block payload exceeded %d bytes", s.maxBufBytes), nil))
		return false
	}
	s.bufferedBytes += n
	return true
}

func (s *anthropicStreamState) handleSSEEvent(sseEv SSEEvent) bool {
	trimmed := strings.TrimSpace(sseEv.Data)
	if trimmed == "" {
		return false
	}
	var env anthropicSSEEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		s.emitError(s.streamError("decode anthropic SSE payload", err))
		return true
	}
	switch firstNonEmpty(env.Type, sseEv.Event) {
	case "ping":
		return false
	case "message_start":
		if env.Message != nil {
			if env.Message.StopReason != "" {
				s.stopReason = mapAnthropicStopReason(env.Message.StopReason)
			}
			if s.usage.merge(env.Message.Usage) {
				return !s.emit(StreamEvent{Type: StreamEventUsage, Usage: s.usage.toUsage()})
			}
		}
	case "content_block_start":
		return s.handleContentBlockStart(env)
	case "content_block_delta":
		return s.handleContentBlockDelta(env)
	case "content_block_stop":
		return s.handleContentBlockStop(env)
	case "message_delta":
		if env.Delta != nil && env.Delta.StopReason != "" {
			s.stopReason = mapAnthropicStopReason(env.Delta.StopReason)
		}
		if s.usage.merge(env.Usage) {
			return !s.emit(StreamEvent{Type: StreamEventUsage, Usage: s.usage.toUsage()})
		}
	case "message_stop":
		return s.handleMessageStop()
	case "error":
		errType := ""
		if env.Error != nil {
			errType = env.Error.Type
		}
		s.emitError(classifyAnthropicSSEError(s.provider, errType, []byte(trimmed)))
		return true
	}
	return false
}

func (s *anthropicStreamState) handleContentBlockStart(env anthropicSSEEnvelope) bool {
	if env.Index == nil || env.ContentBlock == nil {
		s.emitError(s.streamError("content_block_start missing index or content_block", nil))
		return true
	}
	idx, cb := *env.Index, env.ContentBlock
	if _, exists := s.activeBlocks[idx]; !exists && len(s.activeBlocks) >= maxAnthropicActiveBlocks {
		s.emitError(s.streamError(fmt.Sprintf("active content blocks exceeded limit %d", maxAnthropicActiveBlocks), nil))
		return true
	}
	switch cb.Type {
	case "text":
		s.activeBlocks[idx] = &anthropicActiveBlock{kind: "text"}
		if cb.Text != "" {
			return !s.emit(StreamEvent{Type: StreamEventTextDelta, Delta: cb.Text})
		}
	case "thinking":
		if !s.reserveBuffer(len(cb.Signature)) {
			return true
		}
		blk := &anthropicActiveBlock{kind: "thinking"}
		blk.sigBuf.WriteString(cb.Signature)
		s.activeBlocks[idx] = blk
		if cb.Thinking != "" {
			return !s.emit(StreamEvent{Type: StreamEventThinkingDelta, Delta: cb.Thinking})
		}
	case "redacted_thinking":
		if !s.reserveBuffer(len(cb.Data)) {
			return true
		}
		s.activeBlocks[idx] = &anthropicActiveBlock{kind: "redacted_thinking"}
		if cb.Data != "" {
			return !s.emit(StreamEvent{Type: StreamEventRedactedThinking, RedactedData: cb.Data})
		}
	case "tool_use":
		if strings.TrimSpace(cb.ID) == "" || strings.TrimSpace(cb.Name) == "" {
			s.emitError(s.streamError("tool_use content_block_start missing id or name", nil))
			return true
		}
		blk := &anthropicActiveBlock{kind: "tool_use", toolUseID: cb.ID, toolName: cb.Name}
		if trimmedIn := bytes.TrimSpace(cb.Input); len(trimmedIn) > 0 && !bytes.Equal(trimmedIn, []byte("{}")) && !bytes.Equal(trimmedIn, []byte("null")) {
			if !s.reserveBuffer(len(trimmedIn)) {
				return true
			}
			blk.initialInput = cloneBytes(trimmedIn)
		}
		s.activeBlocks[idx] = blk
		return !s.emit(StreamEvent{Type: StreamEventToolUseStart, ToolUseID: cb.ID, ToolName: cb.Name})
	default:
		s.activeBlocks[idx] = &anthropicActiveBlock{kind: cb.Type}
	}
	return false
}

func (s *anthropicStreamState) handleContentBlockDelta(env anthropicSSEEnvelope) bool {
	if env.Index == nil || env.Delta == nil {
		s.emitError(s.streamError("content_block_delta missing index or delta", nil))
		return true
	}
	blk := s.activeBlocks[*env.Index]
	if blk == nil {
		return false
	}
	d := env.Delta
	switch d.Type {
	case "text_delta":
		if d.Text != "" {
			return !s.emit(StreamEvent{Type: StreamEventTextDelta, Delta: d.Text})
		}
	case "thinking_delta":
		if d.Thinking != "" {
			return !s.emit(StreamEvent{Type: StreamEventThinkingDelta, Delta: d.Thinking})
		}
	case "signature_delta":
		if blk.kind == "thinking" && d.Signature != "" {
			if !s.reserveBuffer(len(d.Signature)) {
				return true
			}
			blk.sigBuf.WriteString(d.Signature)
		}
	case "input_json_delta":
		if blk.kind == "tool_use" && d.PartialJSON != "" {
			if !s.reserveBuffer(len(d.PartialJSON)) {
				return true
			}
			blk.inputBuf.WriteString(d.PartialJSON)
			return !s.emit(StreamEvent{Type: StreamEventToolUseDelta, ToolUseID: blk.toolUseID, Delta: d.PartialJSON})
		}
	}
	return false
}

func (s *anthropicStreamState) handleContentBlockStop(env anthropicSSEEnvelope) bool {
	if env.Index == nil {
		return false
	}
	blk := s.activeBlocks[*env.Index]
	if blk == nil {
		return false
	}
	delete(s.activeBlocks, *env.Index)

	switch blk.kind {
	case "thinking":
		if blk.sigBuf.Len() > 0 {
			return !s.emit(StreamEvent{Type: StreamEventThinkingSignature, Signature: blk.sigBuf.String()})
		}
	case "tool_use":
		raw := strings.TrimSpace(blk.inputBuf.String())
		var toolInput json.RawMessage
		switch {
		case raw != "":
			if !isJSONObject([]byte(raw)) {
				// Defer rejection until stop_reason arrives so truncation maps to StopReasonLength.
				s.hasInvalidToolJSON = true
				return false
			}
			toolInput = json.RawMessage(raw)
		case len(blk.initialInput) > 0:
			if !isJSONObject(blk.initialInput) {
				s.hasInvalidToolJSON = true
				return false
			}
			toolInput = blk.initialInput
		default:
			toolInput = json.RawMessage("{}")
		}
		return !s.emit(StreamEvent{Type: StreamEventToolUseEnd, ToolUseID: blk.toolUseID, ToolName: blk.toolName, ToolInput: toolInput})
	}
	return false
}

func (s *anthropicStreamState) handleMessageStop() bool {
	if (s.hasInvalidToolJSON || s.hasActiveToolUse()) && s.stopReason != StopReasonLength {
		s.emitError(s.streamError("incomplete or invalid JSON in tool_use input", nil))
		return true
	}
	s.sawMessageStop = true
	s.emit(StreamEvent{Type: StreamEventDone, StopReason: s.stopReason})
	return true
}

func (s *anthropicStreamState) hasActiveToolUse() bool {
	for _, blk := range s.activeBlocks {
		if blk != nil && blk.kind == "tool_use" {
			return true
		}
	}
	return false
}

func mapAnthropicStopReason(raw string) StopReason {
	switch strings.TrimSpace(raw) {
	case "tool_use":
		return StopReasonToolUse
	case "max_tokens", "model_context_window_exceeded":
		return StopReasonLength
	default:
		return StopReasonStop
	}
}

func classifyAnthropicSSEError(provider, errType string, raw []byte) *ProviderError {
	pe := &ProviderError{
		Provider: provider, WireAPI: WireAPIAnthropicMessages,
		Message: summarizeProviderErrorBody(http.StatusInternalServerError, raw),
	}
	switch strings.TrimSpace(errType) {
	case "authentication_error", "permission_error":
		pe.Kind = ProviderErrorAuth
	case "invalid_request_error", "not_found_error", "request_too_large":
		pe.Kind = ProviderErrorBadRequest
	case "rate_limit_error":
		pe.Kind, pe.Retryable = ProviderErrorRateLimited, true
	case "timeout_error", "request_timeout":
		pe.Kind, pe.Retryable = ProviderErrorTimeout, true
	case "overloaded_error":
		pe.Kind, pe.StatusCode, pe.Retryable = ProviderErrorUpstream, 529, true
	case "api_error":
		pe.Kind, pe.Retryable = ProviderErrorUpstream, true
	default:
		pe.Kind = ProviderErrorStream
	}
	return pe
}
