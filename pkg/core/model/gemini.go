package model

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	// DefaultGeminiBaseURL is the default Google AI Gemini REST API base URL.
	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"

	defaultGeminiProviderName = "google-gemini"
	geminiStreamAction        = ":streamGenerateContent"
	geminiHostOfficial        = "generativelanguage.googleapis.com"
	geminiStreamBufferSize    = 16
)

// GeminiOption configures a GeminiProvider instance.
type GeminiOption func(*GeminiProvider)

// WithGeminiName sets the provider name returned by GeminiProvider.Name.
func WithGeminiName(name string) GeminiOption {
	return func(p *GeminiProvider) {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			p.name = trimmed
		}
	}
}

// WithGeminiBaseURL sets a fallback base URL used when GenerateRequest.Model.BaseURL is empty.
func WithGeminiBaseURL(baseURL string) GeminiOption {
	return func(p *GeminiProvider) { p.baseURL = strings.TrimSpace(baseURL) }
}

// WithGeminiAuth configures the AuthProvider applied to outbound Gemini HTTP requests.
func WithGeminiAuth(auth AuthProvider) GeminiOption {
	return func(p *GeminiProvider) { p.auth = auth }
}

// WithGeminiHeaders sets default HTTP headers merged before per-model CompatConfig.Headers.
func WithGeminiHeaders(headers map[string]string) GeminiOption {
	return func(p *GeminiProvider) {
		if len(headers) > 0 {
			p.headers = cloneMap(headers)
		}
	}
}

// WithGeminiHTTPClient sets a custom *http.Client (global Timeout is always cleared by OpenSSEStream).
func WithGeminiHTTPClient(client *http.Client) GeminiOption {
	return func(p *GeminiProvider) { p.streamCfg.HTTPClient = client }
}

// WithGeminiStreamClient configures OpenSSEStream timeouts, buffer caps, and transport options.
func WithGeminiStreamClient(cfg StreamClientConfig) GeminiOption {
	return func(p *GeminiProvider) { p.streamCfg = cfg }
}

// GeminiProvider implements streaming inference for WireAPIGoogleGemini over pure net/http SSE.
type GeminiProvider struct {
	name      string
	baseURL   string
	auth      AuthProvider
	headers   map[string]string
	streamCfg StreamClientConfig
}

// NewGeminiProvider constructs a GeminiProvider configured with opts.
func NewGeminiProvider(opts ...GeminiOption) *GeminiProvider {
	p := &GeminiProvider{name: defaultGeminiProviderName}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// Name returns the configured provider identifier (defaults to "google-gemini").
func (p *GeminiProvider) Name() string {
	if p == nil || strings.TrimSpace(p.name) == "" {
		return defaultGeminiProviderName
	}
	return p.name
}

// Stream translates req via TransformMessages and opens a Google Gemini :streamGenerateContent SSE stream.
func (p *GeminiProvider) Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	providerName := p.Name()
	wireAPI := WireAPIGoogleGemini
	if req != nil && req.Model.WireAPI != "" {
		wireAPI = req.Model.WireAPI
	}
	if err := ctx.Err(); err != nil {
		return nil, classifyTransportError(providerName, wireAPI, "stream request canceled", err)
	}
	if p == nil {
		return nil, geminiInvalidErr(providerName, WireAPIGoogleGemini, "gemini provider is nil", nil)
	}
	if req == nil {
		return nil, geminiInvalidErr(providerName, WireAPIGoogleGemini, "generate request is nil", nil)
	}
	if req.Model.WireAPI != "" && req.Model.WireAPI != WireAPIGoogleGemini {
		return nil, geminiInvalidErr(providerName, req.Model.WireAPI,
			fmt.Sprintf("unsupported wire_api %q for google-gemini provider", req.Model.WireAPI), nil)
	}

	targetSpec := req.Model.Clone()
	if targetSpec.WireAPI == "" {
		targetSpec.WireAPI = WireAPIGoogleGemini
	}
	baseURL := firstNonEmpty(targetSpec.BaseURL, p.baseURL, DefaultGeminiBaseURL)
	endpointURL, err := buildGeminiStreamURL(providerName, baseURL, targetSpec.Model)
	if err != nil {
		return nil, err
	}
	body, err := buildGeminiRequestBody(providerName, req, targetSpec)
	if err != nil {
		return nil, err
	}

	stream, err := OpenSSEStream(ctx, p.streamCfg, HTTPStreamRequest{
		Provider: providerName,
		Method:   http.MethodPost,
		URL:      endpointURL,
		WireAPI:  WireAPIGoogleGemini,
		Model:    targetSpec.Model,
		Purpose:  usagePurposeFromMetadata(req.Metadata),
		Metadata: req.Metadata,
		Headers:  mergeGeminiHeaders(p.headers, targetSpec.Compat),
		Body:     body,
		Auth:     p.auth,
	})
	if err != nil {
		return nil, err
	}

	ch := make(chan StreamEvent, geminiStreamBufferSize)
	go consumeGeminiSSEStream(ctx, providerName, stream, ch)
	return ch, nil
}

func geminiInvalidErr(provider string, wireAPI WireAPI, msg string, err error) *ProviderError {
	return &ProviderError{Kind: ProviderErrorInvalidInput, Provider: provider, WireAPI: wireAPI, Message: msg, Err: err}
}

func geminiStreamErr(provider, msg string, err error) *ProviderError {
	return &ProviderError{Kind: ProviderErrorStream, Provider: provider, WireAPI: WireAPIGoogleGemini, Message: msg, Err: err}
}

func mergeGeminiHeaders(defaults map[string]string, compat *CompatConfig) map[string]string {
	var compatHeaders map[string]string
	if compat != nil {
		compatHeaders = compat.Headers
	}
	if len(defaults) == 0 && len(compatHeaders) == 0 {
		return nil
	}
	out := make(map[string]string, len(defaults)+len(compatHeaders))
	for k, v := range defaults {
		out[http.CanonicalHeaderKey(k)] = v
	}
	for k, v := range compatHeaders {
		out[http.CanonicalHeaderKey(k)] = v
	}
	return out
}

func buildGeminiStreamURL(providerName, baseURL, rawModelID string) (string, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(rawModelID), "models/")
	if modelID == "" || strings.ContainsAny(modelID, "/?#") {
		return "", geminiInvalidErr(providerName, WireAPIGoogleGemini, "model id is required and must be a single path segment", nil)
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", geminiInvalidErr(providerName, WireAPIGoogleGemini, "expected valid http(s) base_url without userinfo", nil)
	}

	rawEscaped := u.EscapedPath()
	cleanRawPath := strings.TrimRight(rawEscaped, "/")
	trimmedSlashes := len(rawEscaped) - len(cleanRawPath)
	cleanPath := u.Path[:len(u.Path)-trimmedSlashes]
	escapedModel := url.PathEscape(modelID)
	switch {
	case strings.HasSuffix(cleanRawPath, geminiStreamAction):
		u.Path = cleanPath
		u.RawPath = cleanRawPath
	case strings.HasSuffix(cleanRawPath, "/models"):
		u.Path = cleanPath + "/" + modelID + geminiStreamAction
		u.RawPath = cleanRawPath + "/" + escapedModel + geminiStreamAction
	case cleanRawPath == "" && strings.EqualFold(u.Hostname(), geminiHostOfficial):
		u.Path = "/v1beta/models/" + modelID + geminiStreamAction
		u.RawPath = "/v1beta/models/" + escapedModel + geminiStreamAction
	default:
		u.Path = cleanPath + "/models/" + modelID + geminiStreamAction
		u.RawPath = cleanRawPath + "/models/" + escapedModel + geminiStreamAction
	}
	if u.RawPath == u.Path {
		u.RawPath = ""
	}

	q := u.Query()
	q.Set("alt", "sse")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type (
	geminiGenerateRequest struct {
		SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
		Contents          []geminiContent         `json:"contents"`
		Tools             []geminiTool            `json:"tools,omitempty"`
		GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
	}
	geminiContent struct {
		Role  string       `json:"role,omitempty"`
		Parts []geminiPart `json:"parts"`
	}
	geminiPart struct {
		Text             *string                 `json:"text,omitempty"`
		Thought          bool                    `json:"thought,omitempty"`
		ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
		FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
		FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
		InlineData       *struct {
			MIMEType string `json:"mimeType"`
			Data     string `json:"data"`
		} `json:"inlineData,omitempty"`
		FileData *struct {
			MIMEType string `json:"mimeType,omitempty"`
			FileURI  string `json:"fileUri"`
		} `json:"fileData,omitempty"`
	}
	geminiFunctionCall struct {
		ID   string          `json:"id,omitempty"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args,omitempty"`
	}
	geminiFunctionResponse struct {
		ID       string            `json:"id,omitempty"`
		Name     string            `json:"name"`
		Response map[string]string `json:"response"`
	}
	geminiTool struct {
		FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations"`
	}
	geminiFunctionDeclaration struct {
		Name                 string          `json:"name"`
		Description          string          `json:"description,omitempty"`
		ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
	}
	geminiGenerationConfig struct {
		MaxOutputTokens *int                  `json:"maxOutputTokens,omitempty"`
		Temperature     *float64              `json:"temperature,omitempty"`
		StopSequences   []string              `json:"stopSequences,omitempty"`
		ThinkingConfig  *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
	}
	geminiThinkingConfig struct {
		IncludeThoughts *bool  `json:"includeThoughts,omitempty"`
		ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
		ThinkingLevel   string `json:"thinkingLevel,omitempty"`
	}
	geminiStreamChunk struct {
		Candidates []struct {
			Content       *geminiContent `json:"content"`
			FinishReason  string         `json:"finishReason"`
			FinishMessage string         `json:"finishMessage"`
		} `json:"candidates"`
		UsageMetadata  *geminiUsageMetadata `json:"usageMetadata"`
		PromptFeedback *struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	geminiUsageMetadata struct {
		PromptTokenCount        int64  `json:"promptTokenCount"`
		CachedContentTokenCount *int64 `json:"cachedContentTokenCount"`
		CandidatesTokenCount    int64  `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int64  `json:"thoughtsTokenCount"`
	}
)

func buildGeminiRequestBody(providerName string, req *GenerateRequest, target ModelSpec) ([]byte, error) {
	contents, err := encodeGeminiContents(providerName, TransformMessages(req.Messages, target))
	if err != nil {
		return nil, err
	}

	payload := geminiGenerateRequest{Contents: contents}
	if req.System != "" {
		sysText := req.System
		payload.SystemInstruction = &geminiContent{Parts: []geminiPart{{Text: &sysText}}}
	}
	if len(req.Tools) > 0 {
		decls, err := encodeGeminiTools(providerName, req.Tools)
		if err != nil {
			return nil, err
		}
		payload.Tools = []geminiTool{{FunctionDeclarations: decls}}
	}
	payload.GenerationConfig = buildGeminiGenerationConfig(req, target)

	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, geminiInvalidErr(providerName, WireAPIGoogleGemini, "marshal gemini request payload", err)
	}
	return raw, nil
}

func encodeGeminiContents(providerName string, msgs []Message) ([]geminiContent, error) {
	contents := make([]geminiContent, 0, len(msgs))
	for i := range msgs {
		msg := msgs[i]
		var role string
		switch msg.Role {
		case RoleAssistant:
			role = "model"
		case RoleUser, RoleToolResult:
			role = "user"
		default:
			return nil, geminiInvalidErr(providerName, WireAPIGoogleGemini, fmt.Sprintf("unsupported message role %q", msg.Role), nil)
		}

		parts := make([]geminiPart, 0, len(msg.Content))
		for j := range msg.Content {
			part, ok, err := encodeGeminiPart(providerName, msg.Content[j])
			if err != nil {
				return nil, err
			}
			if ok {
				parts = append(parts, part)
			}
		}
		if len(parts) == 0 {
			continue
		}
		// Gemini requires alternating turns; coalesce adjacent user/tool_result or model messages.
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, parts...)
			continue
		}
		contents = append(contents, geminiContent{Role: role, Parts: parts})
	}
	return contents, nil
}

func encodeGeminiPart(providerName string, b ContentBlock) (geminiPart, bool, error) {
	switch b.Type {
	case BlockTypeText:
		if b.Text == "" && b.ThoughtSignature == "" {
			return geminiPart{}, false, nil
		}
		txt := b.Text
		return geminiPart{Text: &txt, ThoughtSignature: b.ThoughtSignature}, true, nil

	case BlockTypeThinking:
		if b.Text == "" && b.ThoughtSignature == "" {
			return geminiPart{}, false, nil
		}
		var textPtr *string
		if b.Text != "" {
			txt := b.Text
			textPtr = &txt
		}
		return geminiPart{Text: textPtr, Thought: true, ThoughtSignature: b.ThoughtSignature}, true, nil

	case BlockTypeRedactedThinking:
		return geminiPart{}, false, nil

	case BlockTypeToolUse:
		if strings.TrimSpace(b.ToolName) == "" {
			return geminiPart{}, false, geminiInvalidErr(providerName, WireAPIGoogleGemini, "tool_use block missing tool_name", nil)
		}
		args, err := normalizeGeminiToolArgs(providerName, b.ToolInput)
		if err != nil {
			return geminiPart{}, false, err
		}
		return geminiPart{
			FunctionCall:     &geminiFunctionCall{ID: b.ToolUseID, Name: b.ToolName, Args: args},
			ThoughtSignature: b.ThoughtSignature,
		}, true, nil

	case BlockTypeToolResult:
		key := "output"
		if b.IsError {
			key = "error"
		}
		return geminiPart{
			FunctionResponse: &geminiFunctionResponse{ID: b.ToolUseID, Name: b.ToolName, Response: map[string]string{key: b.ToolOutput}},
		}, true, nil

	case BlockTypeMedia:
		if b.Media == nil {
			return geminiPart{}, false, nil
		}
		if len(b.Media.Data) > 0 && b.Media.MIME != "" {
			return geminiPart{InlineData: &struct {
				MIMEType string `json:"mimeType"`
				Data     string `json:"data"`
			}{MIMEType: b.Media.MIME, Data: base64.StdEncoding.EncodeToString(b.Media.Data)}}, true, nil
		}
		if b.Media.URL != "" {
			return geminiPart{FileData: &struct {
				MIMEType string `json:"mimeType,omitempty"`
				FileURI  string `json:"fileUri"`
			}{MIMEType: b.Media.MIME, FileURI: b.Media.URL}}, true, nil
		}
		return geminiPart{}, false, nil

	default:
		return geminiPart{}, false, geminiInvalidErr(providerName, WireAPIGoogleGemini, fmt.Sprintf("unsupported content block type %q", b.Type), nil)
	}
}

func normalizeGeminiToolArgs(providerName string, raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(trimmed) {
		return nil, geminiInvalidErr(providerName, WireAPIGoogleGemini, "tool_use tool_input is not valid JSON", nil)
	}
	if trimmed[0] == '{' {
		return cloneBytes(trimmed), nil
	}
	return json.Marshal(map[string]json.RawMessage{"value": trimmed})
}

func encodeGeminiTools(providerName string, tools []ToolDefinition) ([]geminiFunctionDeclaration, error) {
	decls := make([]geminiFunctionDeclaration, 0, len(tools))
	for _, tool := range tools {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			return nil, geminiInvalidErr(providerName, WireAPIGoogleGemini, "tool definition name is required", nil)
		}
		var params json.RawMessage
		if trimmed := bytes.TrimSpace(tool.Parameters); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if !json.Valid(trimmed) {
				return nil, geminiInvalidErr(providerName, WireAPIGoogleGemini, fmt.Sprintf("tool %q parameters is not valid JSON", name), nil)
			}
			params = normalizeGeminiJSONSchema(trimmed)
		}
		decls = append(decls, geminiFunctionDeclaration{
			Name:                 name,
			Description:          tool.Description,
			ParametersJSONSchema: params,
		})
	}
	return decls, nil
}

// normalizeGeminiJSONSchema prepares a standard JSON Schema for Gemini's
// parametersJsonSchema field by stripping JSON Schema "$schema" metadata keys
// (which Gemini rejects) while preserving original bytes verbatim when absent.
func normalizeGeminiJSONSchema(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`"$schema"`)) {
		return cloneBytes(raw)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return cloneBytes(raw)
	}
	if !stripJSONSchemaMeta(root) {
		return cloneBytes(raw)
	}
	cleaned, err := json.Marshal(root)
	if err != nil {
		return cloneBytes(raw)
	}
	return cleaned
}

func stripJSONSchemaMeta(node map[string]any) bool {
	if node == nil {
		return false
	}
	changed := false
	if _, ok := node["$schema"]; ok {
		delete(node, "$schema")
		changed = true
	}
	for _, mapKey := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"} {
		subMap, ok := node[mapKey].(map[string]any)
		if !ok {
			continue
		}
		for _, child := range subMap {
			if childMap, ok := child.(map[string]any); ok && stripJSONSchemaMeta(childMap) {
				changed = true
			}
		}
	}
	for _, objKey := range []string{"items", "additionalProperties", "not", "if", "then", "else", "propertyNames", "contains"} {
		if childMap, ok := node[objKey].(map[string]any); ok && stripJSONSchemaMeta(childMap) {
			changed = true
		}
	}
	for _, listKey := range []string{"anyOf", "oneOf", "allOf", "prefixItems", "items"} {
		list, ok := node[listKey].([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			if childMap, ok := item.(map[string]any); ok && stripJSONSchemaMeta(childMap) {
				changed = true
			}
		}
	}
	return changed
}

func buildGeminiGenerationConfig(req *GenerateRequest, target ModelSpec) *geminiGenerationConfig {
	var cfg geminiGenerationConfig
	hasField := false
	if req.MaxTokens > 0 {
		cfg.MaxOutputTokens = clonePtr(&req.MaxTokens)
		hasField = true
	}
	if req.Temperature != nil {
		cfg.Temperature = clonePtr(req.Temperature)
		hasField = true
	}
	if len(req.StopSequences) > 0 {
		cfg.StopSequences = cloneSlice(req.StopSequences)
		hasField = true
	}
	if thinking := resolveGeminiThinkingConfig(target, req.ThinkingLevel); thinking != nil {
		cfg.ThinkingConfig = thinking
		hasField = true
	}
	if !hasField {
		return nil
	}
	return &cfg
}

func resolveGeminiThinkingConfig(spec ModelSpec, desired ThinkingLevel) *geminiThinkingConfig {
	if !spec.Reasoning {
		return nil
	}
	clamped, param, ok := ResolveThinkingParam(spec, desired)
	if !ok {
		return nil
	}
	trimmed := strings.TrimSpace(param)
	if budget, err := strconv.Atoi(trimmed); err == nil {
		inc := budget != 0
		return &geminiThinkingConfig{ThinkingBudget: &budget, IncludeThoughts: &inc}
	}

	norm := normalizeModelMatchID(spec.Model)
	useLevelEnum := strings.Contains(norm, "gemini-3") || strings.Contains(norm, "gemini-4") || strings.Contains(norm, "deep-think")
	if clamped == ThinkingLevelOff || strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "none") {
		if useLevelEnum {
			if strings.Contains(norm, "flash") {
				return &geminiThinkingConfig{ThinkingLevel: "MINIMAL", IncludeThoughts: boolPtr(false)}
			}
			return nil
		}
		if strings.Contains(norm, "pro") {
			return nil
		}
		zero := 0
		return &geminiThinkingConfig{ThinkingBudget: &zero, IncludeThoughts: boolPtr(false)}
	}
	if useLevelEnum {
		return &geminiThinkingConfig{ThinkingLevel: mapGeminiThinkingLevelEnum(norm, trimmed), IncludeThoughts: boolPtr(true)}
	}
	budget := mapGeminiThinkingBudget(trimmed)
	return &geminiThinkingConfig{ThinkingBudget: &budget, IncludeThoughts: boolPtr(true)}
}

var (
	geminiThinkingEnumTable = map[string]string{
		"minimal": "MINIMAL",
		"low":     "LOW",
		"medium":  "MEDIUM",
		"high":    "HIGH",
		"max":     "HIGH",
		"ultra":   "HIGH",
	}
	geminiThinkingBudgetTable = map[string]int{
		"minimal": 1024,
		"low":     2048,
		"medium":  8192,
	}
)

func isGemini30Pro(norm string) bool {
	return strings.Contains(norm, "gemini-3-pro") ||
		strings.Contains(norm, "gemini-3.0-pro") ||
		strings.Contains(norm, "gemini-3-0-pro")
}

func isGemini4XHighSupported(norm string) bool {
	if !strings.Contains(norm, "gemini-4") {
		return false
	}
	return !strings.Contains(norm, "carbon") &&
		!strings.Contains(norm, "argon") &&
		!strings.Contains(norm, "flash") &&
		!strings.Contains(norm, "lite")
}

func mapGeminiThinkingLevelEnum(norm, param string) string {
	key := strings.ToLower(strings.TrimSpace(param))
	var level string
	switch key {
	case "xhigh", "extra high", "extra_high", "extra-high":
		if isGemini4XHighSupported(norm) {
			level = "XHIGH"
		} else {
			level = "HIGH"
		}
	default:
		if mapped, ok := geminiThinkingEnumTable[key]; ok {
			level = mapped
		} else {
			level = strings.ToUpper(strings.TrimSpace(param))
		}
	}
	// gemini-3-pro (3.0) supports only LOW and HIGH; clamp MEDIUM/MINIMAL downward to LOW.
	// Newer Gemini 3 Pro models (e.g. gemini-3.1-pro) support LOW/MEDIUM/HIGH but not MINIMAL.
	if isGemini30Pro(norm) && (level == "MEDIUM" || level == "MINIMAL") {
		return "LOW"
	}
	if strings.Contains(norm, "pro") && level == "MINIMAL" {
		return "LOW"
	}
	return level
}

func mapGeminiThinkingBudget(param string) int {
	if budget, ok := geminiThinkingBudgetTable[strings.ToLower(strings.TrimSpace(param))]; ok {
		return budget
	}
	return 24576
}

type geminiStreamState struct {
	providerName         string
	callSeq              int
	seenCallIDs          map[string]struct{}
	hasToolCalls         bool
	pendingFinishReason  string
	pendingFinishMessage string
	blockedReason        string
	lastUsage            *Usage
	emittedAny           bool
}

func consumeGeminiSSEStream(ctx context.Context, providerName string, stream *SSEStream, ch chan<- StreamEvent) {
	defer close(ch)
	defer func() { _ = stream.Close() }()

	state := &geminiStreamState{providerName: providerName, seenCallIDs: make(map[string]struct{})}
	for {
		sseEv, err := stream.Next()
		if errors.Is(err, io.EOF) {
			finalizeGeminiStream(ctx, ch, state)
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				_ = emitGeminiStreamErr(ctx, ch, err)
			}
			return
		}

		trimmed := strings.TrimSpace(sseEv.Data)
		if trimmed == "" {
			continue
		}
		if trimmed == "[DONE]" {
			finalizeGeminiStream(ctx, ch, state)
			return
		}

		var chunk geminiStreamChunk
		if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
			_ = emitGeminiStreamErr(ctx, ch, geminiStreamErr(providerName, "decode gemini SSE chunk", err))
			return
		}
		if chunk.Error != nil {
			_ = emitGeminiStreamErr(ctx, ch, classifyGeminiChunkError(providerName, chunk.Error.Code, []byte(trimmed)))
			return
		}
		if !processGeminiChunk(ctx, ch, state, &chunk) {
			return
		}
	}
}

func processGeminiChunk(ctx context.Context, ch chan<- StreamEvent, st *geminiStreamState, chunk *geminiStreamChunk) bool {
	if chunk.PromptFeedback != nil {
		if reason := strings.TrimSpace(chunk.PromptFeedback.BlockReason); reason != "" {
			st.blockedReason = reason
		}
	}
	if len(chunk.Candidates) > 0 {
		cand := chunk.Candidates[0]
		if cand.Content != nil {
			for i := range cand.Content.Parts {
				if !emitGeminiPart(ctx, ch, st, cand.Content.Parts[i]) {
					return false
				}
			}
		}
		if reason := strings.TrimSpace(cand.FinishReason); reason != "" && reason != "FINISH_REASON_UNSPECIFIED" {
			st.pendingFinishReason = reason
			st.pendingFinishMessage = strings.TrimSpace(cand.FinishMessage)
		}
	}
	if chunk.UsageMetadata != nil {
		u := normalizeGeminiUsage(chunk.UsageMetadata)
		st.lastUsage = u
		st.emittedAny = true
		if !emitGeminiStreamEvent(ctx, ch, StreamEvent{Type: StreamEventUsage, Usage: u.Clone()}) {
			return false
		}
	}
	return true
}

func emitGeminiPart(ctx context.Context, ch chan<- StreamEvent, st *geminiStreamState, part geminiPart) bool {
	if part.FunctionCall != nil {
		return emitGeminiFunctionCall(ctx, ch, st, part.FunctionCall, part.ThoughtSignature)
	}
	if part.Thought {
		if part.Text != nil && *part.Text != "" {
			st.emittedAny = true
			return emitGeminiStreamEvent(ctx, ch, StreamEvent{
				Type:             StreamEventThinkingDelta,
				Delta:            *part.Text,
				ThoughtSignature: part.ThoughtSignature,
			})
		}
		if part.ThoughtSignature != "" {
			st.emittedAny = true
			return emitGeminiStreamEvent(ctx, ch, StreamEvent{
				Type:             StreamEventThinkingSignature,
				ThoughtSignature: part.ThoughtSignature,
			})
		}
		return true
	}
	if part.Text != nil && (*part.Text != "" || part.ThoughtSignature != "") {
		st.emittedAny = true
		return emitGeminiStreamEvent(ctx, ch, StreamEvent{
			Type:             StreamEventTextDelta,
			Delta:            *part.Text,
			ThoughtSignature: part.ThoughtSignature,
		})
	}
	if part.ThoughtSignature != "" {
		st.emittedAny = true
		return emitGeminiStreamEvent(ctx, ch, StreamEvent{
			Type:             StreamEventThinkingSignature,
			ThoughtSignature: part.ThoughtSignature,
		})
	}
	return true
}

func emitGeminiFunctionCall(ctx context.Context, ch chan<- StreamEvent, st *geminiStreamState, fc *geminiFunctionCall, thoughtSig string) bool {
	name := strings.TrimSpace(fc.Name)
	if name == "" {
		_ = emitGeminiStreamErr(ctx, ch, geminiStreamErr(st.providerName, "gemini functionCall missing name", nil))
		return false
	}

	args := bytes.TrimSpace(fc.Args)
	if len(args) == 0 || bytes.Equal(args, []byte("null")) {
		args = json.RawMessage(`{}`)
	} else if !json.Valid(args) {
		_ = emitGeminiStreamErr(ctx, ch, geminiStreamErr(st.providerName, fmt.Sprintf("gemini functionCall %q args is not valid JSON", name), nil))
		return false
	}

	callID := st.allocateCallID(fc.ID)
	st.hasToolCalls = true
	st.emittedAny = true

	if !emitGeminiStreamEvent(ctx, ch, StreamEvent{
		Type: StreamEventToolUseStart, ToolUseID: callID, ToolName: name, ThoughtSignature: thoughtSig,
	}) {
		return false
	}
	if !emitGeminiStreamEvent(ctx, ch, StreamEvent{
		Type: StreamEventToolUseDelta, ToolUseID: callID, Delta: string(args),
	}) {
		return false
	}
	return emitGeminiStreamEvent(ctx, ch, StreamEvent{
		Type: StreamEventToolUseEnd, ToolUseID: callID, ToolName: name, ToolInput: cloneBytes(args), ThoughtSignature: thoughtSig,
	})
}

func (st *geminiStreamState) allocateCallID(rawID string) string {
	if id := strings.TrimSpace(rawID); id != "" {
		if _, exists := st.seenCallIDs[id]; !exists {
			st.seenCallIDs[id] = struct{}{}
			return id
		}
	}
	for {
		st.callSeq++
		candidate := "call_" + strconv.Itoa(st.callSeq)
		if _, exists := st.seenCallIDs[candidate]; !exists {
			st.seenCallIDs[candidate] = struct{}{}
			return candidate
		}
	}
}

func normalizeGeminiUsage(meta *geminiUsageMetadata) *Usage {
	return NormalizeUsage(RawUsage{
		InputTokens:        meta.PromptTokenCount,
		CacheReadTokens:    clonePtr(meta.CachedContentTokenCount),
		OutputTokens:       meta.CandidatesTokenCount,
		ReasoningTokens:    meta.ThoughtsTokenCount,
		InputIncludesCache: true,
	})
}

func classifyGeminiChunkError(providerName string, code int, raw []byte) *ProviderError {
	if code >= 400 && code < 600 {
		return ClassifyHTTPStatusError(providerName, WireAPIGoogleGemini, code, nil, raw)
	}
	msg := summarizeProviderErrorBody(0, raw)
	if msg == "" {
		msg = "gemini stream error"
	}
	return &ProviderError{Kind: ProviderErrorUpstream, Provider: providerName, WireAPI: WireAPIGoogleGemini, Message: msg}
}

func finalizeGeminiStream(ctx context.Context, ch chan<- StreamEvent, st *geminiStreamState) {
	if ctx.Err() != nil {
		return
	}
	if st.pendingFinishReason != "" || st.blockedReason != "" {
		stopReason, errMsg := mapGeminiFinishReason(st.pendingFinishReason, st.pendingFinishMessage, st.blockedReason, st.hasToolCalls)
		_ = emitGeminiStreamEvent(ctx, ch, StreamEvent{
			Type: StreamEventDone, StopReason: stopReason, Error: errMsg, Usage: st.lastUsage.Clone(),
		})
		return
	}

	pe := geminiStreamErr(st.providerName, "gemini stream ended before finishReason", nil)
	if !st.emittedAny {
		pe = &ProviderError{
			Kind: ProviderErrorNetwork, Provider: st.providerName, WireAPI: WireAPIGoogleGemini,
			Retryable: true, Message: "stream closed before first event",
		}
	}
	_ = emitGeminiStreamErr(ctx, ch, pe)
}

func mapGeminiFinishReason(finishReason, finishMessage, blockedReason string, hasToolCalls bool) (StopReason, string) {
	switch strings.ToUpper(strings.TrimSpace(finishReason)) {
	case "STOP":
		if hasToolCalls {
			return StopReasonToolUse, ""
		}
		return StopReasonStop, ""
	case "MAX_TOKENS":
		return StopReasonLength, ""
	case "":
		if blockedReason != "" {
			return StopReasonError, "gemini prompt blocked: " + blockedReason
		}
		return StopReasonError, "gemini stream finished with unknown reason"
	default:
		if finishMessage != "" {
			cleaned := summarizeProviderErrorText(finishMessage)
			return StopReasonError, fmt.Sprintf("gemini finishReason %s: %s", finishReason, cleaned)
		}
		return StopReasonError, "gemini finishReason: " + finishReason
	}
}

func emitGeminiStreamErr(ctx context.Context, ch chan<- StreamEvent, err error) bool {
	return emitGeminiStreamEvent(ctx, ch, StreamEvent{Type: StreamEventError, Error: err.Error(), Err: err})
}

func emitGeminiStreamEvent(ctx context.Context, ch chan<- StreamEvent, ev StreamEvent) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case ch <- ev:
		return true
	}
}
