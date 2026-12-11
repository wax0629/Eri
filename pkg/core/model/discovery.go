package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	defaultDiscoveryTimeout   = 15 * time.Second
	maxDiscoveryBodyBytes     = 8 << 20 // 8 MiB metadata response cap
	maxDiscoveryRedirects     = 10
	maxDiscoveryPages         = 20
	anthropicVersionHeaderKey = "anthropic-version"
	anthropicDefaultVersion   = "2023-06-01"
)

// DiscoveryErrorKind categorizes failures encountered while calling GET /models.
type DiscoveryErrorKind string

const (
	// DiscoveryErrorInvalidInput indicates invalid discovery inputs such as a malformed base URL.
	DiscoveryErrorInvalidInput DiscoveryErrorKind = "invalid_input"
	// DiscoveryErrorAuth indicates authentication/authorization failure (HTTP 401/403 or missing credential).
	DiscoveryErrorAuth DiscoveryErrorKind = "auth"
	// DiscoveryErrorNotFound indicates GET /models (and /v1/models fallback) returned HTTP 404.
	DiscoveryErrorNotFound DiscoveryErrorKind = "not_found"
	// DiscoveryErrorRateLimited indicates upstream rate limiting (HTTP 429).
	DiscoveryErrorRateLimited DiscoveryErrorKind = "rate_limited"
	// DiscoveryErrorUpstream indicates a non-2xx upstream HTTP failure (e.g. 5xx or 400).
	DiscoveryErrorUpstream DiscoveryErrorKind = "upstream"
	// DiscoveryErrorNetwork indicates transport, DNS, TLS, timeout, or context cancellation failures.
	DiscoveryErrorNetwork DiscoveryErrorKind = "network"
	// DiscoveryErrorInvalidResponse indicates HTTP 200 returned malformed or unexpected metadata JSON.
	DiscoveryErrorInvalidResponse DiscoveryErrorKind = "invalid_response"
)

var (
	// ErrDiscoveryInvalidInput matches DiscoveryError with kind DiscoveryErrorInvalidInput.
	ErrDiscoveryInvalidInput = errors.New("model discovery invalid input")
	// ErrDiscoveryAuth matches DiscoveryError with kind DiscoveryErrorAuth.
	ErrDiscoveryAuth = errors.New("model discovery authentication failed")
	// ErrDiscoveryNotFound matches DiscoveryError with kind DiscoveryErrorNotFound.
	ErrDiscoveryNotFound = errors.New("model discovery endpoint not found")
	// ErrDiscoveryRateLimited matches DiscoveryError with kind DiscoveryErrorRateLimited.
	ErrDiscoveryRateLimited = errors.New("model discovery rate limited")
	// ErrDiscoveryUpstream matches DiscoveryError with kind DiscoveryErrorUpstream.
	ErrDiscoveryUpstream = errors.New("model discovery upstream error")
	// ErrDiscoveryNetwork matches DiscoveryError with kind DiscoveryErrorNetwork.
	ErrDiscoveryNetwork = errors.New("model discovery network error")
	// ErrDiscoveryInvalidResponse matches DiscoveryError with kind DiscoveryErrorInvalidResponse.
	ErrDiscoveryInvalidResponse = errors.New("model discovery invalid response")
)

// DiscoveryError reports a categorized GET /models discovery failure.
type DiscoveryError struct {
	Kind       DiscoveryErrorKind
	StatusCode int
	URL        string
	Message    string
	Err        error
}

// Error formats a concise diagnostic message without exposing credential headers or URL secrets.
func (e *DiscoveryError) Error() string {
	var parts []string
	parts = append(parts, fmt.Sprintf("model discovery (%s)", e.Kind))
	if e.StatusCode > 0 {
		parts = append(parts, fmt.Sprintf("status=%d", e.StatusCode))
	}
	if e.URL != "" {
		parts = append(parts, fmt.Sprintf("url=%s", redactDiscoveryURL(e.URL)))
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	msg := strings.Join(parts, ": ")
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", msg, e.Err)
	}
	return msg
}

// Unwrap returns the underlying wrapped error, if any.
func (e *DiscoveryError) Unwrap() error {
	return e.Err
}

// Is supports errors.Is checks against the ErrDiscovery* sentinel errors.
func (e *DiscoveryError) Is(target error) bool {
	switch target {
	case ErrDiscoveryInvalidInput:
		return e.Kind == DiscoveryErrorInvalidInput
	case ErrDiscoveryAuth:
		return e.Kind == DiscoveryErrorAuth
	case ErrDiscoveryNotFound:
		return e.Kind == DiscoveryErrorNotFound
	case ErrDiscoveryRateLimited:
		return e.Kind == DiscoveryErrorRateLimited
	case ErrDiscoveryUpstream:
		return e.Kind == DiscoveryErrorUpstream
	case ErrDiscoveryNetwork:
		return e.Kind == DiscoveryErrorNetwork
	case ErrDiscoveryInvalidResponse:
		return e.Kind == DiscoveryErrorInvalidResponse
	default:
		return false
	}
}

// DiscoverRequest configures a free GET /models metadata discovery call (never sends inference requests).
type DiscoverRequest struct {
	ProviderID        string
	WireAPI           WireAPI
	BaseURL           string
	Auth              AuthProvider
	Headers           map[string]string
	HTTPClient        *http.Client
	AllowInsecureHTTP bool
}

// DiscoveredModel pairs an upstream model ID with its auto-inferred ModelConfig defaults.
type DiscoveredModel struct {
	RawID  string      `json:"raw_id"`
	Config ModelConfig `json:"config"`
}

// DiscoveryResult captures the discovered models and endpoint resolution outcome.
type DiscoveryResult struct {
	EndpointURL  string            `json:"endpoint_url"`
	UsedFallback bool              `json:"used_fallback"`
	Models       []DiscoveredModel `json:"models"`
}

// DiscoverModels queries GET /models (falling back to /v1/models on 404 when base_url lacks a version suffix)
// and returns auto-inferred ModelConfig candidates without making any inference/probe POST requests.
func DiscoverModels(ctx context.Context, req DiscoverRequest) (DiscoveryResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.WireAPI != "" && !req.WireAPI.IsValid() {
		return DiscoveryResult{}, &DiscoveryError{
			Kind:    DiscoveryErrorInvalidInput,
			Message: fmt.Sprintf("unsupported wire_api %q", req.WireAPI),
		}
	}

	candidates, err := buildDiscoveryURLs(req.BaseURL)
	if err != nil {
		return DiscoveryResult{}, err
	}

	client := wrapDiscoveryClient(req.HTTPClient)

	for idx, endpointURL := range candidates {
		safeEndpointURL := redactDiscoveryURL(endpointURL)
		status, body, fetchErr := fetchDiscoveryEndpoint(ctx, client, endpointURL, req)
		if fetchErr != nil {
			if status == http.StatusNotFound && idx+1 < len(candidates) {
				continue
			}
			return DiscoveryResult{}, fetchErr
		}
		allItems, nextToken, parseErr := parseDiscoveredModelsPage(body)
		if parseErr != nil {
			return DiscoveryResult{}, &DiscoveryError{
				Kind:       DiscoveryErrorInvalidResponse,
				StatusCode: status,
				URL:        safeEndpointURL,
				Message:    "parse discovery response",
				Err:        parseErr,
			}
		}

		seenTokens := make(map[string]struct{})
		for page := 1; nextToken != ""; page++ {
			if page >= maxDiscoveryPages {
				return DiscoveryResult{}, &DiscoveryError{
					Kind:    DiscoveryErrorInvalidResponse,
					URL:     safeEndpointURL,
					Message: "discovery pagination exceeded maximum page limit",
				}
			}
			if _, dup := seenTokens[nextToken]; dup {
				return DiscoveryResult{}, &DiscoveryError{
					Kind:    DiscoveryErrorInvalidResponse,
					URL:     safeEndpointURL,
					Message: "discovery pagination repeated page token",
				}
			}
			seenTokens[nextToken] = struct{}{}

			pageURL, urlErr := appendPageToken(endpointURL, nextToken)
			if urlErr != nil {
				return DiscoveryResult{}, &DiscoveryError{
					Kind:    DiscoveryErrorInvalidResponse,
					URL:     safeEndpointURL,
					Message: "build paginated discovery URL",
					Err:     redactDiscoveryTransportErr(urlErr),
				}
			}
			pageStatus, pageBody, pageFetchErr := fetchDiscoveryEndpoint(ctx, client, pageURL, req)
			if pageFetchErr != nil {
				return DiscoveryResult{}, pageFetchErr
			}
			pageItems, next, pageParseErr := parseDiscoveredModelsPage(pageBody)
			if pageParseErr != nil {
				return DiscoveryResult{}, &DiscoveryError{
					Kind:       DiscoveryErrorInvalidResponse,
					StatusCode: pageStatus,
					URL:        redactDiscoveryURL(pageURL),
					Message:    "parse paginated discovery response",
					Err:        pageParseErr,
				}
			}
			allItems = append(allItems, pageItems...)
			nextToken = next
		}

		return DiscoveryResult{
			EndpointURL:  safeEndpointURL,
			UsedFallback: idx > 0,
			Models:       finalizeDiscoveredModels(allItems, req.WireAPI),
		}, nil
	}

	return DiscoveryResult{}, &DiscoveryError{
		Kind:       DiscoveryErrorNotFound,
		StatusCode: http.StatusNotFound,
		URL:        redactDiscoveryURL(candidates[len(candidates)-1]),
		Message:    "models metadata endpoint returned 404",
	}
}

// DiscoveryOption configures ModelRegistry.DiscoverModels and DiscoverAndMerge.
type DiscoveryOption func(*discoveryOptions)

type discoveryOptions struct {
	httpClient        *http.Client
	auth              AuthProvider
	authStore         *AuthStore
	headers           map[string]string
	allowInsecureHTTP bool
}

// WithDiscoveryHTTPClient sets a custom *http.Client for model discovery.
func WithDiscoveryHTTPClient(client *http.Client) DiscoveryOption {
	return func(o *discoveryOptions) {
		o.httpClient = client
	}
}

// WithDiscoveryAuth sets an explicit AuthProvider for model discovery.
func WithDiscoveryAuth(auth AuthProvider) DiscoveryOption {
	return func(o *discoveryOptions) {
		o.auth = auth
	}
}

// WithDiscoveryAuthStore resolves credentials from store when no explicit AuthProvider is passed.
func WithDiscoveryAuthStore(store *AuthStore) DiscoveryOption {
	return func(o *discoveryOptions) {
		o.authStore = store
	}
}

// WithDiscoveryHeaders supplies extra HTTP headers for model discovery requests.
func WithDiscoveryHeaders(headers map[string]string) DiscoveryOption {
	return func(o *discoveryOptions) {
		if len(headers) > 0 {
			o.headers = cloneMap(headers)
		}
	}
}

// WithDiscoveryAllowInsecureHTTP permits sending discovery credentials over plaintext http://
// to non-loopback hosts. Defaults to false.
func WithDiscoveryAllowInsecureHTTP(allow bool) DiscoveryOption {
	return func(o *discoveryOptions) {
		o.allowInsecureHTTP = allow
	}
}

// DiscoverModels queries GET /models for an existing provider in r without mutating models.json.
func (r *ModelRegistry) DiscoverModels(ctx context.Context, providerID string, opts ...DiscoveryOption) (DiscoveryResult, error) {
	prov, _, ok := r.providerSnapshot(providerID)
	if !ok {
		return DiscoveryResult{}, fmt.Errorf("%w: %s", ErrProviderNotFound, providerID)
	}
	return discoverProviderModels(ctx, providerID, prov, opts...)
}

// DiscoverAndMerge queries GET /models for providerID and merges inferred candidates into models.json
// while preserving user overrides, locking models where thinking_map_source == "user", and verifying
// that the provider configuration did not change concurrently during discovery.
func (r *ModelRegistry) DiscoverAndMerge(ctx context.Context, providerID string, opts ...DiscoveryOption) (DiscoveryResult, error) {
	prov, rev, ok := r.providerSnapshot(providerID)
	if !ok {
		return DiscoveryResult{}, fmt.Errorf("%w: %s", ErrProviderNotFound, providerID)
	}
	res, err := discoverProviderModels(ctx, providerID, prov, opts...)
	if err != nil {
		return DiscoveryResult{}, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return DiscoveryResult{}, &DiscoveryError{
				Kind:    DiscoveryErrorNetwork,
				URL:     redactDiscoveryURL(res.EndpointURL),
				Message: "discovery canceled before merge",
				Err:     err,
			}
		}
	}
	configs := make([]ModelConfig, len(res.Models))
	for i := range res.Models {
		configs[i] = res.Models[i].Config
	}
	if err := r.mergeDiscoveredModelsWithRev(providerID, rev, configs); err != nil {
		return DiscoveryResult{}, err
	}
	return res, nil
}

func discoverProviderModels(ctx context.Context, providerID string, prov ProviderConfig, opts ...DiscoveryOption) (DiscoveryResult, error) {
	var optCfg discoveryOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&optCfg)
		}
	}

	auth := optCfg.auth
	if auth == nil && optCfg.authStore != nil {
		resolvedAuth, err := optCfg.authStore.AuthProvider(providerID, prov.WireAPI)
		if err != nil && !errors.Is(err, ErrAuthNotFound) {
			return DiscoveryResult{}, &DiscoveryError{
				Kind:    DiscoveryErrorAuth,
				Message: "resolve provider auth",
				Err:     err,
			}
		}
		if err == nil {
			auth = resolvedAuth
		}
	}

	headers := mergeHeaders(prov.Compat, optCfg.headers)
	return DiscoverModels(ctx, DiscoverRequest{
		ProviderID:        providerID,
		WireAPI:           prov.WireAPI,
		BaseURL:           prov.BaseURL,
		Auth:              auth,
		Headers:           headers,
		HTTPClient:        optCfg.httpClient,
		AllowInsecureHTTP: optCfg.allowInsecureHTTP,
	})
}

func mergeHeaders(compat *CompatConfig, extra map[string]string) map[string]string {
	total := len(extra)
	if compat != nil {
		total += len(compat.Headers)
	}
	if total == 0 {
		return nil
	}
	out := make(map[string]string, total)
	if compat != nil {
		for k, v := range compat.Headers {
			out[http.CanonicalHeaderKey(k)] = v
		}
	}
	for k, v := range extra {
		out[http.CanonicalHeaderKey(k)] = v
	}
	return out
}

func wrapDiscoveryClient(base *http.Client) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	} else {
		client = http.Client{Timeout: defaultDiscoveryTimeout}
	}
	installSameOriginRedirectGuard(&client, maxDiscoveryRedirects)
	return &client
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func urlOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

func appendPageToken(endpointURL, pageToken string) (string, error) {
	u, err := url.Parse(endpointURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("pageToken", pageToken)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func buildDiscoveryURLs(rawBaseURL string) ([]string, error) {
	trimmed := strings.TrimSpace(rawBaseURL)
	if trimmed == "" {
		return nil, &DiscoveryError{
			Kind:    DiscoveryErrorInvalidInput,
			Message: "base_url is required for model discovery",
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, &DiscoveryError{
			Kind:    DiscoveryErrorInvalidInput,
			Message: "malformed base_url",
		}
	}
	if u.User != nil {
		return nil, &DiscoveryError{
			Kind:    DiscoveryErrorInvalidInput,
			Message: "base_url must not contain userinfo credentials",
		}
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &DiscoveryError{
			Kind:    DiscoveryErrorInvalidInput,
			Message: "expected http(s) base_url with host",
		}
	}

	cleanPath := strings.TrimRight(u.Path, "/")
	if strings.HasSuffix(cleanPath, "/models") {
		cp := *u
		cp.Path = cleanPath
		return []string{cp.String()}, nil
	}

	primary := *u
	primary.Path = cleanPath + "/models"

	if hasVersionPathSuffix(cleanPath) {
		return []string{primary.String()}, nil
	}

	fallback := *u
	fallback.Path = cleanPath + "/v1/models"
	return []string{primary.String(), fallback.String()}, nil
}

func hasVersionPathSuffix(cleanPath string) bool {
	for _, suffix := range []string{"/v1", "/v1beta", "/v1alpha", "/v2"} {
		if strings.HasSuffix(cleanPath, suffix) {
			return true
		}
	}
	return false
}

func redactDiscoveryURL(raw string) string {
	if raw == "" {
		return ""
	}
	clean, _ := sanitizeURLString(raw)
	return clean
}

func redactDiscoveryTransportErr(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cp := *urlErr
		cp.URL, _ = sanitizeURLString(urlErr.URL)
		if cp.Err != nil {
			if sanitized, changed := sanitizeTransportCauseText(cp.Err.Error()); changed {
				cp.Err = &redactedCauseError{msg: sanitized, cause: cp.Err}
			}
		}
		return &cp
	}
	if sanitized, changed := sanitizeTransportCauseText(err.Error()); changed {
		return &redactedCauseError{msg: sanitized, cause: err}
	}
	return err
}

func validateDiscoveryTransportSafety(httpReq *http.Request, req DiscoverRequest, safeEndpointURL string) error {
	if httpReq == nil || httpReq.URL == nil {
		return nil
	}
	if strings.EqualFold(httpReq.URL.Scheme, "http") &&
		!req.AllowInsecureHTTP &&
		hasDiscoveryCredentials(httpReq, req) &&
		!isLoopbackHost(httpReq.URL.Hostname()) {
		return &DiscoveryError{
			Kind:    DiscoveryErrorInvalidInput,
			URL:     safeEndpointURL,
			Message: "refusing to send credentials over plaintext http to non-loopback host (set AllowInsecureHTTP to override)",
		}
	}
	return nil
}

func hasDiscoveryCredentials(httpReq *http.Request, req DiscoverRequest) bool {
	if req.Auth != nil || hasSensitiveHeaders(req.Headers) {
		return true
	}
	if httpReq != nil {
		for k, vals := range httpReq.Header {
			for _, v := range vals {
				if strings.TrimSpace(v) == "" {
					continue
				}
				if isSensitiveHeaderKey(k) || looksLikeSecretValue(v, nil) {
					return true
				}
			}
		}
		if httpReq.URL != nil && hasSensitiveQueryCredentials(httpReq.URL.RawQuery) {
			return true
		}
	}
	return false
}

func fetchDiscoveryEndpoint(
	ctx context.Context,
	client *http.Client,
	endpointURL string,
	req DiscoverRequest,
) (int, []byte, error) {
	safeURL := redactDiscoveryURL(endpointURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return 0, nil, &DiscoveryError{
			Kind:    DiscoveryErrorInvalidInput,
			URL:     safeURL,
			Message: "build HTTP GET request",
			Err:     redactDiscoveryTransportErr(err),
		}
	}
	httpReq.Header.Set("Accept", "application/json")
	for k, v := range req.Headers {
		if !isValidHTTPHeaderName(k) || strings.ContainsAny(v, "\r\n") {
			return 0, nil, &DiscoveryError{
				Kind:    DiscoveryErrorInvalidInput,
				URL:     safeURL,
				Message: fmt.Sprintf("invalid HTTP header %q", k),
			}
		}
		httpReq.Header.Set(k, v)
	}
	if req.WireAPI == WireAPIAnthropicMessages && httpReq.Header.Get(anthropicVersionHeaderKey) == "" {
		httpReq.Header.Set(anthropicVersionHeaderKey, anthropicDefaultVersion)
	}
	if err := validateDiscoveryTransportSafety(httpReq, req, safeURL); err != nil {
		return 0, nil, err
	}
	if req.Auth != nil {
		if err := req.Auth.Apply(ctx, httpReq); err != nil {
			return 0, nil, &DiscoveryError{
				Kind:    DiscoveryErrorAuth,
				URL:     safeURL,
				Message: "apply auth credentials",
				Err:     redactDiscoveryTransportErr(err),
			}
		}
	}

	// #nosec G704 -- endpointURL is validated as an explicit user/provider http(s) base_url in buildDiscoveryURLs.
	resp, err := client.Do(httpReq)
	if err != nil {
		return 0, nil, &DiscoveryError{
			Kind:    DiscoveryErrorNetwork,
			URL:     safeURL,
			Message: "GET /models transport failed",
			Err:     redactDiscoveryTransportErr(err),
		}
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBodyBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return resp.StatusCode, nil, &DiscoveryError{
			Kind:       DiscoveryErrorNetwork,
			StatusCode: resp.StatusCode,
			URL:        safeURL,
			Message:    "read response body",
			Err:        redactDiscoveryTransportErr(readErr),
		}
	}
	if len(body) > maxDiscoveryBodyBytes {
		return resp.StatusCode, nil, &DiscoveryError{
			Kind:       DiscoveryErrorInvalidResponse,
			StatusCode: resp.StatusCode,
			URL:        safeURL,
			Message:    "response body exceeded maximum metadata limit",
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, body, nil
	}

	return resp.StatusCode, body, classifyHTTPStatusError(resp.StatusCode, safeURL, body)
}

func classifyHTTPStatusError(statusCode int, endpointURL string, body []byte) error {
	kind := DiscoveryErrorUpstream
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		kind = DiscoveryErrorAuth
	case http.StatusNotFound:
		kind = DiscoveryErrorNotFound
	case http.StatusTooManyRequests:
		kind = DiscoveryErrorRateLimited
	}
	return &DiscoveryError{
		Kind:       kind,
		StatusCode: statusCode,
		URL:        redactDiscoveryURL(endpointURL),
		Message:    summarizeProviderErrorBody(statusCode, body),
	}
}

func extractErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var payload struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return ""
	}
	switch v := payload.Error.(type) {
	case string:
		if v != "" {
			return v
		}
	case map[string]any:
		if msg, ok := v["message"].(string); ok && msg != "" {
			return msg
		}
	}
	return payload.Message
}

type rawDiscoveredModel struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	DisplayName         string   `json:"display_name"`
	DisplayNameCamel    string   `json:"displayName"`
	ContextWindow       int      `json:"context_window"`
	ContextLength       int      `json:"context_length"`
	MaxContextLength    int      `json:"max_context_length"`
	InputTokenLimit     int      `json:"inputTokenLimit"`
	InputTokenLimitSn   int      `json:"input_token_limit"`
	MaxOutput           int      `json:"max_output"`
	MaxOutputTokens     int      `json:"max_output_tokens"`
	MaxCompletionTokens int      `json:"max_completion_tokens"`
	OutputTokenLimit    int      `json:"outputTokenLimit"`
	OutputTokenLimitSn  int      `json:"output_token_limit"`
	Inputs              []string `json:"inputs"`
	InputModalities     []string `json:"input_modalities"`
	Reasoning           *bool    `json:"reasoning"`
	Thinking            *bool    `json:"thinking"`
	SupportsTools       *bool    `json:"supports_tools"`
	SupportedParameters []string `json:"supported_parameters"`
	Architecture        *struct {
		InputModalities []string `json:"input_modalities"`
	} `json:"architecture"`
	Capabilities *struct {
		Reasoning *bool `json:"reasoning"`
		Tools     *bool `json:"tools"`
		Vision    *bool `json:"vision"`
	} `json:"capabilities"`
	TopProvider *struct {
		ContextLength       int `json:"context_length"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	} `json:"top_provider"`
}

func parseDiscoveredModelsPage(body []byte) ([]rawDiscoveredModel, string, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, "", errors.New("empty JSON response")
	}

	var items []rawDiscoveredModel
	var nextPageToken string
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, "", err
		}
	case '{':
		var envelope struct {
			Data               json.RawMessage `json:"data"`
			Models             json.RawMessage `json:"models"`
			NextPageToken      string          `json:"nextPageToken"`
			NextPageTokenSnake string          `json:"next_page_token"`
		}
		if err := json.Unmarshal(trimmed, &envelope); err != nil {
			return nil, "", err
		}
		switch {
		case len(envelope.Data) > 0 && string(envelope.Data) != "null":
			if err := json.Unmarshal(envelope.Data, &items); err != nil {
				return nil, "", err
			}
		case len(envelope.Models) > 0 && string(envelope.Models) != "null":
			if err := json.Unmarshal(envelope.Models, &items); err != nil {
				return nil, "", err
			}
		default:
			return nil, "", errors.New("JSON object missing \"data\" or \"models\" array")
		}
		nextPageToken = strings.TrimSpace(firstNonEmpty(envelope.NextPageToken, envelope.NextPageTokenSnake))
	default:
		return nil, "", errors.New("unexpected non-JSON response payload")
	}
	return items, nextPageToken, nil
}

func finalizeDiscoveredModels(items []rawDiscoveredModel, wireAPI WireAPI) []DiscoveredModel {
	seen := make(map[string]struct{}, len(items))
	out := make([]DiscoveredModel, 0, len(items))
	for i := range items {
		hint, ok := items[i].toHint()
		if !ok {
			continue
		}
		if _, dup := seen[hint.ID]; dup {
			continue
		}
		seen[hint.ID] = struct{}{}
		out = append(out, DiscoveredModel{
			RawID:  hint.ID,
			Config: InferModelConfig(wireAPI, hint),
		})
	}
	return out
}

func (r rawDiscoveredModel) toHint() (MetadataHint, bool) {
	id := strings.TrimSpace(r.ID)
	if id == "" && r.Name != "" {
		id = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(r.Name), "models/"))
	}
	if validateModelID(id) != nil {
		return MetadataHint{}, false
	}

	displayName := firstNonEmpty(r.DisplayName, r.DisplayNameCamel)
	if displayName == "" && r.ID != "" && r.Name != "" && r.Name != r.ID {
		displayName = r.Name
	}

	var topCtxWin, topMaxOut int
	if r.TopProvider != nil {
		topCtxWin = r.TopProvider.ContextLength
		topMaxOut = r.TopProvider.MaxCompletionTokens
	}
	ctxWin := firstPositive(r.ContextWindow, r.ContextLength, r.MaxContextLength, r.InputTokenLimit, r.InputTokenLimitSn, topCtxWin)
	maxOut := firstPositive(r.MaxOutput, r.MaxOutputTokens, r.MaxCompletionTokens, r.OutputTokenLimit, r.OutputTokenLimitSn, topMaxOut)

	var inputs []string
	switch {
	case len(r.Inputs) > 0:
		inputs = r.Inputs
	case len(r.InputModalities) > 0:
		inputs = r.InputModalities
	case r.Architecture != nil && len(r.Architecture.InputModalities) > 0:
		inputs = r.Architecture.InputModalities
	case r.Capabilities != nil && r.Capabilities.Vision != nil && *r.Capabilities.Vision:
		inputs = []string{"text", "image"}
	}

	reasoning := firstBoolPtr(r.Reasoning, r.Thinking)
	if reasoning == nil && r.Capabilities != nil {
		reasoning = r.Capabilities.Reasoning
	}
	if reasoning == nil && slices.Contains(r.SupportedParameters, "reasoning") {
		v := true
		reasoning = &v
	}

	supportsTools := r.SupportsTools
	if supportsTools == nil && r.Capabilities != nil {
		supportsTools = r.Capabilities.Tools
	}
	if supportsTools == nil && slices.Contains(r.SupportedParameters, "tools") {
		v := true
		supportsTools = &v
	}

	return MetadataHint{
		ID:            id,
		DisplayName:   displayName,
		ContextWindow: ctxWin,
		MaxOutput:     maxOut,
		Inputs:        inputs,
		HasReasoning:  reasoning,
		SupportsTools: supportsTools,
	}, true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstBoolPtr(vals ...*bool) *bool {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}
