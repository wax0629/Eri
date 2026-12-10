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
	"strings"
)

const (
	defaultOpenAIResponsesBaseURL = "https://api.openai.com/v1"
	openAIResponsesStreamBufCap   = 16
	contentSlotText               = 0
	contentSlotThinking           = 1
)

// OpenAIResponsesOption configures an OpenAIResponsesProvider instance.
type OpenAIResponsesOption func(*OpenAIResponsesProvider)

// OpenAIResponsesProvider implements Provider for WireAPIOpenAIResponses over pure net/http SSE.
type OpenAIResponsesProvider struct {
	name, baseURL string
	auth          AuthProvider
	headers       map[string]string
	streamCfg     StreamClientConfig
}

// NewOpenAIResponsesProvider constructs a streaming Provider for OpenAI Responses API endpoints.
func NewOpenAIResponsesProvider(opts ...OpenAIResponsesOption) *OpenAIResponsesProvider {
	p := &OpenAIResponsesProvider{}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// WithOpenAIResponsesName sets the provider identifier returned by Name().
func WithOpenAIResponsesName(name string) OpenAIResponsesOption {
	return func(p *OpenAIResponsesProvider) { p.name = strings.TrimSpace(name) }
}

// WithOpenAIResponsesBaseURL sets the fallback base URL used when req.Model.BaseURL is empty.
func WithOpenAIResponsesBaseURL(baseURL string) OpenAIResponsesOption {
	return func(p *OpenAIResponsesProvider) { p.baseURL = strings.TrimSpace(baseURL) }
}

// WithOpenAIResponsesAuth configures the AuthProvider used to inject credentials into requests.
func WithOpenAIResponsesAuth(auth AuthProvider) OpenAIResponsesOption {
	return func(p *OpenAIResponsesProvider) { p.auth = auth }
}

// WithOpenAIResponsesHeaders sets default extra HTTP headers merged with req.Model.Compat.Headers.
func WithOpenAIResponsesHeaders(headers map[string]string) OpenAIResponsesOption {
	return func(p *OpenAIResponsesProvider) {
		if len(headers) > 0 {
			p.headers = cloneMap(headers)
		}
	}
}

// WithOpenAIResponsesHTTPClient configures the HTTP client used for streaming requests.
// OpenSSEStream always disables Client.Timeout and enforces header/idle timeouts instead.
func WithOpenAIResponsesHTTPClient(client *http.Client) OpenAIResponsesOption {
	return func(p *OpenAIResponsesProvider) { p.streamCfg.HTTPClient = client }
}

// WithOpenAIResponsesStreamConfig configures timeouts, SSE limits, and insecure-HTTP behavior.
func WithOpenAIResponsesStreamConfig(cfg StreamClientConfig) OpenAIResponsesOption {
	return func(p *OpenAIResponsesProvider) {
		prev := p.streamCfg.HTTPClient
		p.streamCfg = cfg
		if p.streamCfg.HTTPClient == nil {
			p.streamCfg.HTTPClient = prev
		}
	}
}

// Name returns the configured provider name (defaults to "openai-responses").
func (p *OpenAIResponsesProvider) Name() string {
	if p == nil || strings.TrimSpace(p.name) == "" {
		return string(WireAPIOpenAIResponses)
	}
	return p.name
}

// Stream translates req into an OpenAI Responses streaming request and emits Canonical IR StreamEvents.
func (p *OpenAIResponsesProvider) Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error) {
	if p == nil {
		return nil, newResponsesErr(string(WireAPIOpenAIResponses), ProviderErrorInvalidInput, "openai-responses provider is nil", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, classifyTransportError(p.Name(), WireAPIOpenAIResponses, "stream request canceled", err)
	}
	httpReq, err := p.buildStreamRequest(req)
	if err != nil {
		return nil, err
	}
	stream, err := OpenSSEStream(ctx, p.streamCfg, httpReq)
	if err != nil {
		return nil, err
	}
	ch := make(chan StreamEvent, openAIResponsesStreamBufCap)
	go p.consumeStream(ctx, stream, ch)
	return ch, nil
}

func (p *OpenAIResponsesProvider) buildStreamRequest(req *GenerateRequest) (HTTPStreamRequest, error) {
	prov := p.Name()
	switch {
	case req == nil:
		return HTTPStreamRequest{}, newResponsesErr(prov, ProviderErrorInvalidInput, "generate request is nil", nil)
	case strings.TrimSpace(req.Model.Model) == "":
		return HTTPStreamRequest{}, newResponsesErr(prov, ProviderErrorInvalidInput, "model id is required", nil)
	case req.Model.WireAPI != "" && req.Model.WireAPI != WireAPIOpenAIResponses:
		return HTTPStreamRequest{}, newResponsesErr(prov, ProviderErrorInvalidInput, fmt.Sprintf("unexpected wire_api %q for openai-responses", req.Model.WireAPI), nil)
	case req.MaxTokens < 0:
		return HTTPStreamRequest{}, newResponsesErr(prov, ProviderErrorInvalidInput, "max_tokens must be >= 0", nil)
	case req.Temperature != nil && (math.IsNaN(*req.Temperature) || math.IsInf(*req.Temperature, 0)):
		return HTTPStreamRequest{}, newResponsesErr(prov, ProviderErrorInvalidInput, "temperature must be a finite number", nil)
	}
	endpointURL, err := buildOpenAIResponsesURL(prov, req.Model.BaseURL, p.baseURL)
	if err != nil {
		return HTTPStreamRequest{}, err
	}
	targetSpec := req.Model.Clone()
	if targetSpec.WireAPI == "" {
		targetSpec.WireAPI = WireAPIOpenAIResponses
	}
	tools, err := encodeResponsesTools(req.Tools)
	if err != nil {
		return HTTPStreamRequest{}, newResponsesErr(prov, ProviderErrorInvalidInput, err.Error(), nil)
	}
	payload := responsesCreateReq{
		Model: req.Model.Model, Instructions: req.System,
		Input: encodeResponsesInput(TransformMessages(req.Messages, targetSpec)), Tools: tools,
		MaxOutputTokens: req.MaxTokens, Temperature: clonePtr(req.Temperature), Stream: true,
	}
	compat := req.Model.Compat
	supportsStore := compat == nil || compat.SupportsStore == nil || *compat.SupportsStore
	if supportsStore {
		storeFalse := false
		payload.Store = &storeFalse
	}
	if compat == nil || compat.SupportsReasoningEffort == nil || *compat.SupportsReasoningEffort {
		if clamped, effort, ok := ResolveThinkingParam(targetSpec, req.ThinkingLevel); ok && effort != "" {
			payload.Reasoning = &responsesReasoningParam{Effort: effort}
			if clamped != ThinkingLevelOff && supportsStore {
				payload.Include = []string{"reasoning.encrypted_content"}
			}
		}
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return HTTPStreamRequest{}, newResponsesErr(prov, ProviderErrorInvalidInput, "marshal openai-responses request", err)
	}
	return HTTPStreamRequest{
		Provider: prov, Method: http.MethodPost, URL: endpointURL, WireAPI: WireAPIOpenAIResponses,
		Headers: mergeResponsesHeaders(p.headers, compat), Body: rawBody, Auth: p.auth,
	}, nil
}

func buildOpenAIResponsesURL(provider, specBaseURL, fallbackBaseURL string) (string, error) {
	raw := firstNonEmpty(strings.TrimSpace(specBaseURL), firstNonEmpty(strings.TrimSpace(fallbackBaseURL), defaultOpenAIResponsesBaseURL))
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", newResponsesErr(provider, ProviderErrorInvalidInput, "expected valid http(s) base_url without userinfo", nil)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/responses") {
		u.Path += "/responses"
	}
	return u.String(), nil
}

func mergeResponsesHeaders(base map[string]string, compat *CompatConfig) map[string]string {
	if len(base) == 0 && (compat == nil || len(compat.Headers) == 0) {
		return nil
	}
	out := make(map[string]string, len(base))
	for k, v := range base {
		out[http.CanonicalHeaderKey(k)] = v
	}
	if compat != nil {
		for k, v := range compat.Headers {
			out[http.CanonicalHeaderKey(k)] = v
		}
	}
	return out
}

type responsesReasoningParam struct {
	Effort string `json:"effort"`
}

type responsesToolDef struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict,omitempty"`
}

type responsesCreateReq struct {
	Model           string                   `json:"model"`
	Instructions    string                   `json:"instructions,omitempty"`
	Input           []any                    `json:"input"`
	Tools           []responsesToolDef       `json:"tools,omitempty"`
	MaxOutputTokens int                      `json:"max_output_tokens,omitempty"`
	Temperature     *float64                 `json:"temperature,omitempty"`
	Reasoning       *responsesReasoningParam `json:"reasoning,omitempty"`
	Include         []string                 `json:"include,omitempty"`
	Store           *bool                    `json:"store,omitempty"`
	Stream          bool                     `json:"stream"`
}

type responsesContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Refusal  string `json:"refusal,omitempty"`
}

func encodeResponsesTools(tools []ToolDefinition) ([]responsesToolDef, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out, strictFalse := make([]responsesToolDef, 0, len(tools)), false
	for _, td := range tools {
		if strings.TrimSpace(td.Name) == "" {
			return nil, errors.New("tool definition name must not be empty")
		}
		params := bytes.TrimSpace(td.Parameters)
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		} else if !json.Valid(params) {
			return nil, fmt.Errorf("tool %q parameters contain invalid JSON", td.Name)
		}
		out = append(out, responsesToolDef{
			Type: "function", Name: td.Name, Description: td.Description, Parameters: cloneBytes(params), Strict: &strictFalse,
		})
	}
	return out, nil
}

func encodeResponsesInput(msgs []Message) []any {
	type msgItem struct {
		Type    string                 `json:"type"`
		Role    string                 `json:"role"`
		Content []responsesContentPart `json:"content"`
	}
	type reasoningItem struct {
		Type             string                 `json:"type"`
		Summary          []responsesContentPart `json:"summary"`
		EncryptedContent string                 `json:"encrypted_content"`
	}
	type fnCallItem struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	type fnOutputItem struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Output string `json:"output"`
	}
	items := make([]any, 0, len(msgs))
	for i := range msgs {
		switch msgs[i].Role {
		case RoleUser:
			parts := make([]responsesContentPart, 0, len(msgs[i].Content))
			for _, b := range msgs[i].Content {
				switch b.Type {
				case BlockTypeText:
					parts = append(parts, responsesContentPart{Type: "input_text", Text: b.Text})
				case BlockTypeMedia:
					if u := mediaToImageURL(b.Media); u != "" {
						parts = append(parts, responsesContentPart{Type: "input_image", ImageURL: u})
					}
				}
			}
			if len(parts) > 0 {
				items = append(items, msgItem{Type: "message", Role: "user", Content: parts})
			}
		case RoleAssistant:
			var textParts []responsesContentPart
			flushText := func() {
				if len(textParts) > 0 {
					items = append(items, msgItem{Type: "message", Role: "assistant", Content: textParts})
					textParts = nil
				}
			}
			for _, b := range msgs[i].Content {
				switch b.Type {
				case BlockTypeThinking:
					flushText()
					if b.Signature == "" {
						continue
					}
					summary := make([]responsesContentPart, 0, 1)
					if b.Text != "" {
						summary = append(summary, responsesContentPart{Type: "summary_text", Text: b.Text})
					}
					items = append(items, reasoningItem{Type: "reasoning", Summary: summary, EncryptedContent: b.Signature})
				case BlockTypeText:
					textParts = append(textParts, responsesContentPart{Type: "output_text", Text: b.Text})
				case BlockTypeToolUse:
					flushText()
					items = append(items, fnCallItem{
						Type: "function_call", CallID: b.ToolUseID, Name: b.ToolName,
						Arguments: firstNonEmpty(strings.TrimSpace(string(b.ToolInput)), "{}"),
					})
				}
			}
			flushText()
		case RoleToolResult:
			for _, b := range msgs[i].Content {
				if b.Type != BlockTypeToolResult {
					continue
				}
				output := b.ToolOutput
				if b.IsError && output == "" {
					output = "Tool execution failed"
				}
				items = append(items, fnOutputItem{Type: "function_call_output", CallID: b.ToolUseID, Output: output})
			}
		}
	}
	return items
}

func mediaToImageURL(m *Media) string {
	if m == nil {
		return ""
	}
	if u := strings.TrimSpace(m.URL); u != "" {
		return u
	}
	mime := strings.TrimSpace(m.MIME)
	if len(m.Data) > 0 && strings.HasPrefix(strings.ToLower(mime), "image/") {
		return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(m.Data)
	}
	return ""
}

type responsesWireItem struct {
	ID               string                 `json:"id"`
	Type             string                 `json:"type"`
	Status           string                 `json:"status"`
	CallID           string                 `json:"call_id"`
	Name             string                 `json:"name"`
	Arguments        string                 `json:"arguments"`
	EncryptedContent string                 `json:"encrypted_content"`
	Content          []responsesContentPart `json:"content"`
	Summary          []responsesContentPart `json:"summary"`
}

type responsesErrorObj struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type responsesUsageObj struct {
	InputTokens        int64 `json:"input_tokens"`
	InputTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        int64 `json:"output_tokens"`
	OutputTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type responsesResponseObj struct {
	Status            string              `json:"status"`
	Output            []responsesWireItem `json:"output"`
	Usage             *responsesUsageObj  `json:"usage"`
	Error             *responsesErrorObj  `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

type responsesSSEPayload struct {
	Type        string                `json:"type"`
	ItemID      string                `json:"item_id"`
	OutputIndex *int                  `json:"output_index"`
	Delta       string                `json:"delta"`
	Text        string                `json:"text"`
	Refusal     string                `json:"refusal"`
	Arguments   string                `json:"arguments"`
	Name        string                `json:"name"`
	CallID      string                `json:"call_id"`
	Item        *responsesWireItem    `json:"item"`
	Part        *responsesContentPart `json:"part"`
	Response    *responsesResponseObj `json:"response"`
	Error       *responsesErrorObj    `json:"error"`
	Code        string                `json:"code"`
	Message     string                `json:"message"`
}

type responsesItemState struct {
	itemID, itemType, toolUseID, toolName, encryptedContent string
	argsBuf                                                 strings.Builder
	toolStarted, toolEnded, needSummarySep, emittedSig      bool
	sawDelta                                                [2]bool
}

type responsesStreamState struct {
	provider            string
	byItemID            map[string]*responsesItemState
	byOutputIndex       map[int]*responsesItemState
	sawCompletedToolUse bool
	sawUnboundDelta     [2]bool
	emittedAny          bool
	terminated          bool
}

func (p *OpenAIResponsesProvider) consumeStream(ctx context.Context, stream *SSEStream, ch chan<- StreamEvent) {
	defer func() { _ = stream.Close(); close(ch) }()
	state := &responsesStreamState{
		provider: p.Name(), byItemID: make(map[string]*responsesItemState), byOutputIndex: make(map[int]*responsesItemState),
	}
	emit := func(ev StreamEvent) bool {
		if ev.Type != StreamEventError {
			state.emittedAny = true
		}
		return emitStreamEvent(ctx, ch, ev)
	}
	emitErr := func(err error) {
		pe := ensureResponsesProviderError(p.Name(), err)
		_ = emit(StreamEvent{Type: StreamEventError, Error: pe.Error(), Err: pe})
	}
	for {
		sseEv, err := stream.Next()
		if errors.Is(err, io.EOF) {
			if !state.terminated && ctx.Err() == nil {
				pe := newResponsesErr(p.Name(), ProviderErrorNetwork, "stream ended before terminal response event", nil)
				pe.Retryable = true
				emitErr(pe)
			}
			return
		}
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, ErrProviderCanceled) {
				emitErr(err)
			}
			return
		}
		data := strings.TrimSpace(sseEv.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			if !state.terminated {
				pe := newResponsesErr(p.Name(), ProviderErrorStream, "stream terminated with [DONE] before terminal response event", nil)
				pe.Retryable = !state.emittedAny
				emitErr(pe)
			}
			return
		}
		var payload responsesSSEPayload
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			emitErr(newResponsesErr(p.Name(), ProviderErrorStream, "decode SSE event payload", err))
			return
		}
		if !state.handleEvent(firstNonEmpty(payload.Type, sseEv.Event), &payload, emit, emitErr) {
			return
		}
	}
}

func (s *responsesStreamState) handleEvent(eventType string, p *responsesSSEPayload, emit func(StreamEvent) bool, emitErr func(error)) bool {
	switch eventType {
	case "response.output_item.added":
		if p.Item == nil {
			return true
		}
		st := s.itemState(p.Item.ID, p.OutputIndex, p.Item.Type, p.Item.EncryptedContent)
		if p.Item.Type == "function_call" && st != nil {
			return s.appendToolDelta(st, p.Item.CallID, p.Item.Name, p.Item.Arguments, emit)
		}
	case "response.output_text.delta", "response.refusal.delta":
		return s.emitContentDelta(p.ItemID, p.OutputIndex, contentSlotText, p.Delta, emit)
	case "response.output_text.done":
		return s.emitContentFallback(p.ItemID, p.OutputIndex, contentSlotText, p.Text, emit)
	case "response.refusal.done":
		return s.emitContentFallback(p.ItemID, p.OutputIndex, contentSlotText, firstNonEmpty(p.Refusal, p.Text), emit)
	case "response.content_part.done":
		if p.Part != nil && (p.Part.Type == "output_text" || p.Part.Type == "refusal") {
			txt := p.Part.Text
			if p.Part.Type == "refusal" {
				txt = firstNonEmpty(p.Part.Refusal, p.Part.Text)
			}
			return s.emitContentFallback(p.ItemID, p.OutputIndex, contentSlotText, txt, emit)
		}
	case "response.reasoning_summary_part.added":
		if st := s.itemState(p.ItemID, p.OutputIndex, "", ""); st != nil && st.sawDelta[contentSlotThinking] {
			st.needSummarySep = true
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.reasoning.delta":
		return s.emitContentDelta(p.ItemID, p.OutputIndex, contentSlotThinking, p.Delta, emit)
	case "response.reasoning_summary_text.done", "response.reasoning_text.done", "response.reasoning.done":
		return s.emitContentFallback(p.ItemID, p.OutputIndex, contentSlotThinking, p.Text, emit)
	case "response.function_call_arguments.delta":
		if st := s.itemState(p.ItemID, p.OutputIndex, "", ""); st != nil && !st.toolEnded {
			return s.appendToolDelta(st, p.CallID, p.Name, p.Delta, emit)
		}
	case "response.function_call_arguments.done":
		st := s.itemState(p.ItemID, p.OutputIndex, "", "")
		if st == nil && p.CallID != "" && p.Name != "" {
			st = s.itemState(p.ItemID, p.OutputIndex, "function_call", "")
		}
		if st != nil {
			return s.finalizeToolCall(st, p.Arguments, p.CallID, p.Name, emit, emitErr)
		}
	case "response.output_item.done":
		return s.handleOutputItemDone(p.OutputIndex, p.Item, emit, emitErr)
	case "response.completed", "response.incomplete":
		return s.handleTerminalResponse(eventType, p.Response, emit, emitErr)
	case "response.failed", "error":
		var respErr *responsesErrorObj
		if p.Response != nil {
			respErr = p.Response.Error
		}
		if respErr == nil {
			respErr = p.Error
		}
		emitErr(classifyResponsesStreamError(s.provider, respErr, p.Code, p.Message))
		s.terminated = true
		return false
	}
	return true
}

func (s *responsesStreamState) itemState(itemID string, outputIndex *int, createType, enc string) *responsesItemState {
	var st *responsesItemState
	if itemID != "" {
		st = s.byItemID[itemID]
	}
	if st == nil && outputIndex != nil {
		st = s.byOutputIndex[*outputIndex]
	}
	if st == nil {
		if createType == "" || (itemID == "" && outputIndex == nil) {
			return nil
		}
		st = &responsesItemState{itemID: itemID, itemType: createType}
	}
	st.itemID, st.itemType = firstNonEmpty(st.itemID, itemID), firstNonEmpty(st.itemType, createType)
	if outputIndex != nil {
		s.byOutputIndex[*outputIndex] = st
	}
	if st.itemID != "" {
		s.byItemID[st.itemID] = st
	}
	if enc != "" {
		st.encryptedContent = enc
	}
	return st
}

func (s *responsesStreamState) startToolIfReady(st *responsesItemState, callID, name string, emit func(StreamEvent) bool) bool {
	st.toolUseID = firstNonEmpty(st.toolUseID, firstNonEmpty(callID, st.itemID))
	st.toolName = firstNonEmpty(st.toolName, name)
	if !st.toolStarted && st.toolUseID != "" && st.toolName != "" {
		st.toolStarted = true
		return emit(StreamEvent{Type: StreamEventToolUseStart, ToolUseID: st.toolUseID, ToolName: st.toolName})
	}
	return true
}

func (s *responsesStreamState) appendToolDelta(st *responsesItemState, callID, name, delta string, emit func(StreamEvent) bool) bool {
	if !s.startToolIfReady(st, callID, name, emit) {
		return false
	}
	if delta != "" {
		st.argsBuf.WriteString(delta)
		if st.toolStarted {
			return emit(StreamEvent{Type: StreamEventToolUseDelta, ToolUseID: st.toolUseID, ToolName: st.toolName, Delta: delta})
		}
	}
	return true
}

func contentSlotTypes(slot int) (StreamEventType, string) {
	if slot == contentSlotThinking {
		return StreamEventThinkingDelta, "reasoning"
	}
	return StreamEventTextDelta, "message"
}

func (s *responsesStreamState) emitContentDelta(itemID string, outputIndex *int, slot int, delta string, emit func(StreamEvent) bool) bool {
	if delta == "" {
		return true
	}
	evType, itemType := contentSlotTypes(slot)
	if st := s.itemState(itemID, outputIndex, itemType, ""); st != nil {
		if slot == contentSlotThinking && st.needSummarySep {
			st.needSummarySep = false
			if !emit(StreamEvent{Type: evType, Delta: "\n\n"}) {
				return false
			}
		}
		st.sawDelta[slot] = true
	} else {
		s.sawUnboundDelta[slot] = true
	}
	return emit(StreamEvent{Type: evType, Delta: delta})
}

func (s *responsesStreamState) emitContentFallback(itemID string, outputIndex *int, slot int, text string, emit func(StreamEvent) bool) bool {
	if text == "" {
		return true
	}
	st := s.itemState(itemID, outputIndex, "", "")
	if (st != nil && st.sawDelta[slot]) || (st == nil && s.sawUnboundDelta[slot]) {
		return true
	}
	if st != nil {
		if slot == contentSlotThinking && st.needSummarySep {
			st.needSummarySep = false
			text = "\n\n" + text
		}
		st.sawDelta[slot] = true
	}
	evType, _ := contentSlotTypes(slot)
	return emit(StreamEvent{Type: evType, Delta: text})
}

func joinWireParts(parts []responsesContentPart, sep string) string {
	var nonEmpty []string
	for _, part := range parts {
		txt := part.Text
		if part.Type == "refusal" {
			txt = firstNonEmpty(part.Refusal, part.Text)
		}
		if txt != "" {
			nonEmpty = append(nonEmpty, txt)
		}
	}
	return strings.Join(nonEmpty, sep)
}

func (s *responsesStreamState) handleOutputItemDone(outputIndex *int, item *responsesWireItem, emit func(StreamEvent) bool, emitErr func(error)) bool {
	if item == nil {
		return true
	}
	st := s.itemState(item.ID, outputIndex, item.Type, item.EncryptedContent)
	if st == nil {
		st = &responsesItemState{itemID: item.ID, itemType: item.Type, encryptedContent: item.EncryptedContent}
	}
	switch item.Type {
	case "reasoning":
		if !s.emitContentFallback(item.ID, outputIndex, contentSlotThinking, joinWireParts(item.Summary, "\n\n"), emit) {
			return false
		}
		if enc := firstNonEmpty(item.EncryptedContent, st.encryptedContent); enc != "" && !st.emittedSig {
			st.emittedSig = true
			return emit(StreamEvent{Type: StreamEventThinkingSignature, Signature: enc})
		}
	case "message":
		return s.emitContentFallback(item.ID, outputIndex, contentSlotText, joinWireParts(item.Content, ""), emit)
	case "function_call":
		if item.Status != "incomplete" && !st.toolEnded {
			return s.finalizeToolCall(st, item.Arguments, item.CallID, item.Name, emit, emitErr)
		}
	}
	return true
}

func (s *responsesStreamState) finalizeToolCall(st *responsesItemState, finalArgs, callID, name string, emit func(StreamEvent) bool, emitErr func(error)) bool {
	if st.toolEnded {
		return true
	}
	if !s.startToolIfReady(st, callID, name, emit) {
		return false
	}
	if st.toolUseID == "" || st.toolName == "" {
		emitErr(newResponsesErr(s.provider, ProviderErrorStream, "function_call item missing call_id or name", nil))
		s.terminated = true
		return false
	}
	rawArgs := firstNonEmpty(finalArgs, st.argsBuf.String())
	if strings.TrimSpace(rawArgs) == "" {
		rawArgs = "{}"
	}
	if !json.Valid([]byte(rawArgs)) {
		emitErr(newResponsesErr(s.provider, ProviderErrorStream, fmt.Sprintf("function_call %q produced invalid JSON arguments", st.toolName), nil))
		s.terminated = true
		return false
	}
	st.toolEnded, s.sawCompletedToolUse = true, true
	return emit(StreamEvent{Type: StreamEventToolUseEnd, ToolUseID: st.toolUseID, ToolName: st.toolName, ToolInput: json.RawMessage(rawArgs)})
}

func (s *responsesStreamState) handleTerminalResponse(eventType string, resp *responsesResponseObj, emit func(StreamEvent) bool, emitErr func(error)) bool {
	if resp != nil && resp.Status == "failed" {
		emitErr(classifyResponsesStreamError(s.provider, resp.Error, "", ""))
		s.terminated = true
		return false
	}
	isIncomplete := eventType == "response.incomplete" || (resp != nil && resp.Status == "incomplete")
	if resp != nil && !isIncomplete {
		for idx := range resp.Output {
			outIdx := idx
			if !s.handleOutputItemDone(&outIdx, &resp.Output[idx], emit, emitErr) {
				return false
			}
		}
	}
	if isIncomplete && resp != nil && resp.IncompleteDetails != nil && resp.IncompleteDetails.Reason == "content_filter" {
		emitErr(newResponsesErr(s.provider, ProviderErrorUpstream, "response incomplete: content_filter", nil))
		s.terminated = true
		return false
	}
	if resp != nil && resp.Usage != nil {
		if !emit(StreamEvent{Type: StreamEventUsage, Usage: normalizeResponsesUsage(resp.Usage)}) {
			return false
		}
	}
	stopReason := StopReasonStop
	if isIncomplete {
		stopReason = StopReasonLength
	} else if s.sawCompletedToolUse {
		stopReason = StopReasonToolUse
	}
	s.terminated = true
	_ = emit(StreamEvent{Type: StreamEventDone, StopReason: stopReason})
	return false
}

func normalizeResponsesUsage(u *responsesUsageObj) *Usage {
	if u == nil {
		return nil
	}
	var cached *int64
	if u.InputTokensDetails != nil && u.InputTokensDetails.CachedTokens != nil {
		cached = clonePtr(u.InputTokensDetails.CachedTokens)
	}
	var reasoning int64
	if u.OutputTokensDetails != nil && u.OutputTokensDetails.ReasoningTokens != nil {
		reasoning = *u.OutputTokensDetails.ReasoningTokens
	}
	return NormalizeUsage(RawUsage{
		InputTokens: u.InputTokens, CacheReadTokens: cached, OutputTokens: u.OutputTokens,
		ReasoningTokens: reasoning, InputIncludesCache: true, OutputIncludesReasoning: true,
	})
}

func classifyResponsesStreamError(provider string, errObj *responsesErrorObj, fallbackCode, fallbackMsg string) *ProviderError {
	code, msg, errType := strings.TrimSpace(fallbackCode), strings.TrimSpace(fallbackMsg), ""
	if errObj != nil {
		code = firstNonEmpty(strings.TrimSpace(errObj.Code), code)
		msg = firstNonEmpty(strings.TrimSpace(errObj.Message), msg)
		errType = strings.TrimSpace(errObj.Type)
	}
	msg = summarizeErrorText(firstNonEmpty(msg, firstNonEmpty(code, "upstream responses stream error")))
	pe := newResponsesErr(provider, ProviderErrorUpstream, msg, nil)
	switch strings.ToLower(firstNonEmpty(code, errType)) {
	case "rate_limit_exceeded", "too_many_requests":
		pe.Kind, pe.Retryable = ProviderErrorRateLimited, true
	case "server_error", "internal_error", "overloaded", "engine_overloaded_error":
		pe.Kind, pe.Retryable = ProviderErrorUpstream, true
	case "timeout", "request_timeout":
		pe.Kind, pe.Retryable = ProviderErrorTimeout, true
	case "invalid_api_key", "authentication_error", "permission_error", "unauthorized":
		pe.Kind = ProviderErrorAuth
	case "invalid_request_error", "context_length_exceeded", "model_not_found", "invalid_prompt":
		pe.Kind = ProviderErrorBadRequest
	}
	return pe
}

func newResponsesErr(provider string, kind ProviderErrorKind, msg string, err error) *ProviderError {
	return &ProviderError{Kind: kind, Provider: provider, WireAPI: WireAPIOpenAIResponses, Message: msg, Err: err}
}

func summarizeErrorText(raw string) string {
	cleaned := redactErrorSecrets(truncateUTF8Bytes(strings.TrimSpace(raw), maxProviderErrorScanBytes))
	if len(cleaned) > maxProviderErrorTextBytes {
		return truncateUTF8Bytes(cleaned, maxProviderErrorTextBytes)
	}
	return cleaned
}

func ensureResponsesProviderError(provider string, err error) *ProviderError {
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe
	}
	pe = newResponsesErr(provider, ProviderErrorStream, summarizeErrorText(err.Error()), err)
	pe.Retryable = IsRetryableError(err)
	return pe
}

func emitStreamEvent(ctx context.Context, ch chan<- StreamEvent, ev StreamEvent) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case ch <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}
