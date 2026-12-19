package model

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type wireObserverCtxKey struct{}
type wireAttemptCtxKey struct{}

// WireRequestEvent captures the final protocol-translated, credential-redacted
// outbound model request at the serialization/dispatch boundary (covering initial
// calls, retries, compaction summaries, and background calls).
type WireRequestEvent struct {
	Timestamp  time.Time         `json:"timestamp"`
	Provider   string            `json:"provider"`
	WireAPI    WireAPI           `json:"wire_api"`
	Model      string            `json:"model"`
	Purpose    UsagePurpose      `json:"purpose,omitempty"`
	Attempt    int               `json:"attempt"`
	Method     string            `json:"method"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       []byte            `json:"body,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Redactions []string          `json:"redactions,omitempty"`
}

// Clone returns a deep copy of e with independent Headers, Body, Metadata, and Redactions.
func (e WireRequestEvent) Clone() WireRequestEvent {
	cp := e
	cp.Headers = cloneMap(e.Headers)
	cp.Body = bytes.Clone(e.Body)
	cp.Metadata = cloneMap(e.Metadata)
	cp.Redactions = cloneSlice(e.Redactions)
	return cp
}

// WireObserver receives redacted final wire-level model requests immediately before dispatch.
// Implementations should be lightweight and non-blocking; observation must never mutate
// caller state or inject credentials.
type WireObserver interface {
	ObserveWireRequest(ctx context.Context, ev WireRequestEvent)
}

// WireObserverFunc adapts a function to the WireObserver interface.
type WireObserverFunc func(ctx context.Context, ev WireRequestEvent)

// ObserveWireRequest invokes f(ctx, ev) when f is non-nil.
func (f WireObserverFunc) ObserveWireRequest(ctx context.Context, ev WireRequestEvent) {
	if f != nil {
		f(ctx, ev)
	}
}

type multiWireObserver struct {
	observers []WireObserver
}

func (m *multiWireObserver) ObserveWireRequest(ctx context.Context, ev WireRequestEvent) {
	for i, obs := range m.observers {
		if obs == nil {
			continue
		}
		if i < len(m.observers)-1 {
			obs.ObserveWireRequest(ctx, ev.Clone())
		} else {
			obs.ObserveWireRequest(ctx, ev)
		}
	}
}

// WithWireObserver attaches obs to ctx so downstream model providers emit a redacted
// WireRequestEvent at their final serialization/dispatch boundary.
// If ctx already carries one or more WireObservers, obs is appended in registration order.
// Passing a nil observer returns ctx unchanged (or context.Background() if ctx is nil).
func WithWireObserver(ctx context.Context, obs WireObserver) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if obs == nil {
		return ctx
	}
	existing := WireObserverFromContext(ctx)
	if existing == nil {
		return context.WithValue(ctx, wireObserverCtxKey{}, obs)
	}
	var list []WireObserver
	if m, ok := existing.(*multiWireObserver); ok {
		list = append(list, m.observers...)
	} else {
		list = append(list, existing)
	}
	if m, ok := obs.(*multiWireObserver); ok {
		list = append(list, m.observers...)
	} else {
		list = append(list, obs)
	}
	return context.WithValue(ctx, wireObserverCtxKey{}, &multiWireObserver{observers: list})
}

// WireObserverFromContext returns the WireObserver attached to ctx, or nil if none is set.
func WireObserverFromContext(ctx context.Context) WireObserver {
	if ctx == nil {
		return nil
	}
	obs, _ := ctx.Value(wireObserverCtxKey{}).(WireObserver)
	return obs
}

func withWireAttempt(ctx context.Context, attempt int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if attempt < 1 {
		attempt = 1
	}
	return context.WithValue(ctx, wireAttemptCtxKey{}, attempt)
}

func wireAttemptFromContext(ctx context.Context) int {
	if ctx == nil {
		return 1
	}
	if n, ok := ctx.Value(wireAttemptCtxKey{}).(int); ok && n >= 1 {
		return n
	}
	return 1
}

func usagePurposeFromMetadata(meta map[string]string) UsagePurpose {
	if len(meta) == 0 {
		return ""
	}
	return UsagePurpose(strings.TrimSpace(meta[MetadataKeyPurpose]))
}

// AuthRedactionHints declares HTTP header names and URL query parameter keys that carry
// credentials applied by an AuthProvider, ensuring wire observers redact them even when the
// request already contained the same header/query value prior to Auth.Apply.
type AuthRedactionHints struct {
	HeaderNames []string
	QueryKeys   []string
}

// AuthRedactionDescriber is an optional interface that an AuthProvider may implement
// to explicitly report credential-bearing header names and query parameter keys
// independently of before/after value diffs.
type AuthRedactionDescriber interface {
	RedactionHints() AuthRedactionHints
}

type authRedactionHints struct {
	headerKeys map[string]struct{}
	queryKeys  map[string]struct{}
}

func (h *authRedactionHints) addDeclared(declared AuthRedactionHints) {
	for _, name := range declared.HeaderNames {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if h.headerKeys == nil {
			h.headerKeys = make(map[string]struct{})
		}
		h.headerKeys[http.CanonicalHeaderKey(trimmed)] = struct{}{}
	}
	for _, key := range declared.QueryKeys {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			continue
		}
		if h.queryKeys == nil {
			h.queryKeys = make(map[string]struct{})
		}
		h.queryKeys[trimmed] = struct{}{}
	}
}

func collectAuthRedactionHints(auth AuthProvider, preDeclared AuthRedactionHints, preHeaders http.Header, preQuery url.Values, httpReq *http.Request) authRedactionHints {
	var hints authRedactionHints
	hints.addDeclared(preDeclared)
	if desc, ok := auth.(AuthRedactionDescriber); ok {
		hints.addDeclared(desc.RedactionHints())
	}
	if httpReq == nil {
		return hints
	}
	for k, vals := range httpReq.Header {
		canon := http.CanonicalHeaderKey(k)
		if !slices.Equal(preHeaders.Values(canon), vals) {
			if hints.headerKeys == nil {
				hints.headerKeys = make(map[string]struct{})
			}
			hints.headerKeys[canon] = struct{}{}
		}
	}
	if httpReq.URL != nil && httpReq.URL.RawQuery != "" {
		postQuery := httpReq.URL.Query()
		for k, vals := range postQuery {
			if !slices.Equal(preQuery[k], vals) {
				if hints.queryKeys == nil {
					hints.queryKeys = make(map[string]struct{})
				}
				hints.queryKeys[k] = struct{}{}
			}
		}
	}
	return hints
}

func emitHTTPWireRequest(ctx context.Context, obs WireObserver, req HTTPStreamRequest, httpReq *http.Request, body []byte, attempt int, hints authRedactionHints) {
	if obs == nil || httpReq == nil {
		return
	}
	if attempt < 1 {
		attempt = 1
	}
	var rawURL string
	if httpReq.URL != nil {
		rawURL = httpReq.URL.String()
	}
	sanitizedURL, urlRedactions := sanitizeWireURL(rawURL, hints.queryKeys)
	sanitizedHeaders, headerRedactions := sanitizeWireHeaders(httpReq.Header, hints.headerKeys)
	sanitizedMeta, metaRedactions := sanitizeWireMetadata(req.Metadata)

	redactions := make([]string, 0, len(urlRedactions)+len(headerRedactions)+len(metaRedactions))
	redactions = append(redactions, urlRedactions...)
	redactions = append(redactions, headerRedactions...)
	redactions = append(redactions, metaRedactions...)
	slices.Sort(redactions)
	redactions = slices.Compact(redactions)

	purpose := req.Purpose
	if purpose == "" {
		purpose = usagePurposeFromMetadata(req.Metadata)
	}

	ev := WireRequestEvent{
		Timestamp:  time.Now().UTC(),
		Provider:   req.Provider,
		WireAPI:    req.WireAPI,
		Model:      req.Model,
		Purpose:    purpose,
		Attempt:    attempt,
		Method:     httpReq.Method,
		URL:        sanitizedURL,
		Headers:    sanitizedHeaders,
		Body:       bytes.Clone(body),
		Metadata:   sanitizedMeta,
		Redactions: redactions,
	}
	obs.ObserveWireRequest(ctx, ev)
}

type replayWireBody struct {
	Model         string           `json:"model,omitempty"`
	System        string           `json:"system,omitempty"`
	Messages      []Message        `json:"messages,omitempty"`
	Tools         []ToolDefinition `json:"tools,omitempty"`
	ThinkingLevel ThinkingLevel    `json:"thinking_level,omitempty"`
	MaxTokens     int              `json:"max_tokens,omitempty"`
	Temperature   *float64         `json:"temperature,omitempty"`
	StopSequences []string         `json:"stop_sequences,omitempty"`
}

func emitReplayWireRequest(ctx context.Context, providerName string, req *GenerateRequest) {
	obs := WireObserverFromContext(ctx)
	if obs == nil {
		return
	}

	ev := WireRequestEvent{
		Timestamp: time.Now().UTC(),
		Provider:  providerName,
		Attempt:   wireAttemptFromContext(ctx),
		Method:    http.MethodPost,
		URL:       "replay://" + cmp.Or(strings.TrimSpace(providerName), defaultReplayProviderName),
		Body:      []byte("{}"),
	}

	if req != nil {
		ev.Provider = cmp.Or(strings.TrimSpace(req.Model.Provider), providerName)
		ev.WireAPI = req.Model.WireAPI
		ev.Model = req.Model.Model
		ev.Purpose = usagePurposeFromMetadata(req.Metadata)

		var redactions []string
		if strings.TrimSpace(req.Model.BaseURL) != "" {
			sanitizedURL, urlRed := sanitizeWireURL(req.Model.BaseURL, nil)
			ev.URL = sanitizedURL
			redactions = append(redactions, urlRed...)
		} else if ev.Model != "" {
			ev.URL = "replay://" + cmp.Or(ev.Provider, defaultReplayProviderName) + "/" + ev.Model
		}

		if req.Model.Compat != nil && len(req.Model.Compat.Headers) > 0 {
			hdr := make(http.Header, len(req.Model.Compat.Headers))
			for k, v := range req.Model.Compat.Headers {
				hdr.Set(k, v)
			}
			sanitizedHeaders, hdrRed := sanitizeWireHeaders(hdr, nil)
			ev.Headers = sanitizedHeaders
			redactions = append(redactions, hdrRed...)
		}

		if len(req.Metadata) > 0 {
			sanitizedMeta, metaRed := sanitizeWireMetadata(req.Metadata)
			ev.Metadata = sanitizedMeta
			redactions = append(redactions, metaRed...)
		}

		ev.Body = encodeReplayWireBody(ev.Provider, req)

		if len(redactions) > 0 {
			slices.Sort(redactions)
			ev.Redactions = slices.Compact(redactions)
		}
	}

	if ev.Metadata == nil {
		ev.Metadata = make(map[string]string, 1)
	}
	ev.Metadata[MetadataKeyTransport] = "replay"

	obs.ObserveWireRequest(ctx, ev)
}

func encodeReplayWireBody(providerName string, req *GenerateRequest) []byte {
	if req == nil {
		return []byte("{}")
	}
	if req.Model.WireAPI.IsValid() && strings.TrimSpace(req.Model.Model) != "" {
		target := req.Model.Clone()
		var (
			raw []byte
			err error
		)
		switch target.WireAPI {
		case WireAPIAnthropicMessages:
			raw, err = buildAnthropicRequestBody(req)
		case WireAPIOpenAICompletions:
			raw, err = buildOpenAICompletionsBody(providerName, req, target, TransformMessages(req.Messages, target), target.Compat)
		case WireAPIOpenAIResponses:
			raw, err = buildOpenAIResponsesBody(providerName, req, target)
		case WireAPIGoogleGemini:
			raw, err = buildGeminiRequestBody(providerName, req, target)
		}
		if err == nil && len(raw) > 0 {
			return raw
		}
	}

	payload := replayWireBody{
		Model:         req.Model.Model,
		System:        req.System,
		Messages:      TransformMessages(req.Messages, req.Model),
		Tools:         req.Tools,
		ThinkingLevel: req.ThinkingLevel,
		MaxTokens:     req.MaxTokens,
		Temperature:   clonePtr(req.Temperature),
		StopSequences: cloneSlice(req.StopSequences),
	}
	if raw, err := json.Marshal(payload); err == nil {
		return raw
	}
	return []byte("{}")
}

func sanitizeWireURL(raw string, authQueryKeys map[string]struct{}) (string, []string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	var redactions []string
	u, err := url.Parse(trimmed)
	if err != nil {
		cleaned := sanitizeErrorText(trimmed, nil)
		if cleaned != trimmed {
			redactions = append(redactions, "url:raw")
		}
		return cleaned, redactions
	}
	if u.User != nil {
		u.User = nil
		redactions = append(redactions, "url:userinfo")
	}
	if u.RawQuery != "" {
		q, parseErr := url.ParseQuery(u.RawQuery)
		if parseErr != nil {
			u.RawQuery = "redacted=1"
			redactions = append(redactions, "query:*")
		} else {
			for k, vals := range q {
				_, authTouched := authQueryKeys[k]
				if authTouched || isSensitiveQueryKey(k) || anySecretValue(vals, nil) {
					q.Set(k, "REDACTED")
					redactions = append(redactions, "query:"+k)
				}
			}
			u.RawQuery = q.Encode()
		}
	}
	if u.Fragment != "" && (looksLikeSecretValue(u.Fragment, nil) || containsSensitiveToken(u.Fragment)) {
		u.Fragment = "REDACTED"
		redactions = append(redactions, "url:fragment")
	}
	if u.Path != "" {
		if cleanPath := sanitizeErrorText(u.Path, nil); cleanPath != u.Path {
			u.Path = cleanPath
			u.RawPath = ""
			redactions = append(redactions, "url:path")
		}
	}
	return u.String(), redactions
}

func sanitizeWireHeaders(hdr http.Header, authHeaderKeys map[string]struct{}) (map[string]string, []string) {
	if len(hdr) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(hdr))
	var redactions []string
	for k, vals := range hdr {
		canon := http.CanonicalHeaderKey(k)
		_, authTouched := authHeaderKeys[canon]
		if authTouched || isSensitiveHeaderKey(canon) || anySecretValue(vals, nil) {
			out[canon] = redactedValue
			redactions = append(redactions, "header:"+canon)
			continue
		}
		joined := strings.Join(vals, ", ")
		cleaned := sanitizeErrorText(joined, nil)
		out[canon] = cleaned
		if cleaned != joined {
			redactions = append(redactions, "header:"+canon)
		}
	}
	return out, redactions
}

func sanitizeWireMetadata(meta map[string]string) (map[string]string, []string) {
	if len(meta) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(meta))
	var redactions []string
	for k, v := range meta {
		if isSensitiveMetadataKey(k) || looksLikeSecretValue(v, nil) {
			out[k] = redactedValue
			redactions = append(redactions, "metadata:"+k)
			continue
		}
		cleaned := sanitizeErrorText(v, nil)
		out[k] = cleaned
		if cleaned != v {
			redactions = append(redactions, "metadata:"+k)
		}
	}
	return out, redactions
}
