package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	// SourceTrustUntrustedExternalWeb marks content and search hits as untrusted third-party web data.
	SourceTrustUntrustedExternalWeb = "untrusted_external_web"

	// DefaultRequestTimeout is the default per-request timeout for web page fetches and search requests.
	DefaultRequestTimeout = 20 * time.Second
	// DefaultMaxRedirects is the default maximum number of HTTP redirects followed per request.
	DefaultMaxRedirects = 5
	// DefaultMaxBodyBytes is the default hard byte limit (4 MiB) for downloaded HTTP response bodies.
	DefaultMaxBodyBytes int64 = 4 << 20
	// DefaultPageLines is the default number of lines returned per ReadPage call when Limit == 0.
	DefaultPageLines = 200
	// DefaultPageMaxBytes is the default byte budget (32 KiB) returned per ReadPage call when MaxBytes == 0.
	DefaultPageMaxBytes = 32 << 10
	// DefaultCacheMaxEntries is the default maximum number of extracted pages held in the LRU cache.
	DefaultCacheMaxEntries = 64
	// DefaultCacheTTL is the default time-to-live for cached extracted web pages.
	DefaultCacheTTL = 5 * time.Minute
	// DefaultCacheMaxEntryBytes is the default byte cap for caching a single extracted page.
	DefaultCacheMaxEntryBytes = 2 << 20
	// DefaultCacheMaxTotalBytes is the default total memory budget across all cached extracted pages.
	DefaultCacheMaxTotalBytes = 16 << 20
	// DefaultUserAgent is the default User-Agent header sent on outbound HTTP requests.
	DefaultUserAgent = "EriWeb/1.0 (+https://github.com/wax0629/Eri)"
)

// ReadPageRequest describes a bounded, paginated fetch and extraction of an HTTP or HTTPS web page.
// Fields align 1:1 with pkg/tools.ReadWebRequest for thin Wave 2 host adaptation.
type ReadPageRequest struct {
	SessionID string
	URL       string
	Offset    int  // 1-based starting line; 0 defaults to 1, negative values are invalid.
	Limit     int  // Maximum lines to return; 0 uses client default, negative values are invalid.
	MaxBytes  int  // Maximum content bytes per page; 0 uses client default, negative values are invalid.
	NoCache   bool // When true, bypasses the extraction cache and refreshes the cached entry.
}

// ReadPageResult returns extracted page text, provenance metadata, and 1-based pagination bounds.
// Fields align 1:1 with pkg/tools.ReadWebResult plus cache and trust metadata.
type ReadPageResult struct {
	URL              string `json:"url"`
	FinalURL         string `json:"final_url"`
	Title            string `json:"title,omitempty"`
	ContentType      string `json:"content_type,omitempty"`
	Content          string `json:"content"`
	StartLine        int    `json:"start_line"`
	EndLine          int    `json:"end_line"`
	TotalLines       int    `json:"total_lines"`
	TotalBytes       int    `json:"total_bytes"`
	Truncated        bool   `json:"truncated"`
	NextOffset       int    `json:"next_offset,omitempty"`
	WrappedLongLines bool   `json:"wrapped_long_lines,omitempty"`
	CacheHit         bool   `json:"cache_hit,omitempty"`
	SourceTrust      string `json:"source_trust"`
}

// ClientOption configures a web Client during construction.
type ClientOption func(*clientConfig) error

type clientConfig struct {
	requestTimeout       time.Duration
	maxRedirects         int
	maxBodyBytes         int64
	defaultPageLines     int
	defaultPageMaxBytes  int
	cacheMaxEntries      int
	cacheTTL             time.Duration
	cacheMaxEntryBytes   int
	cacheMaxTotalBytes   int
	userAgent            string
	httpClient           *http.Client
	allowPrivateNetworks bool
	lookupIP             lookupIPFunc
	now                  func() time.Time
	searchProvider       SearchProvider
	searchConfig         *SearchConfig
	proxyConfig          *ProxyConfig
	resolvedProxy        *resolvedProxy
	allowedCIDRsSet      bool
	allowedCIDRsRaw      []string
	allowedCIDRs         []netip.Prefix
}

// WithRequestTimeout sets the per-request timeout applied to every fetch and search HTTP call.
func WithRequestTimeout(d time.Duration) ClientOption {
	return func(cfg *clientConfig) error {
		if d <= 0 {
			return fmt.Errorf("%w: request timeout must be > 0, got %s", ErrInvalidConfig, d)
		}
		cfg.requestTimeout = d
		return nil
	}
}

// WithMaxRedirects sets the maximum number of HTTP redirects followed per request (0 disables redirects).
func WithMaxRedirects(n int) ClientOption {
	return func(cfg *clientConfig) error {
		if n < 0 {
			return fmt.Errorf("%w: max redirects must be >= 0, got %d", ErrInvalidConfig, n)
		}
		cfg.maxRedirects = n
		return nil
	}
}

// WithMaxBodyBytes sets the hard upper bound on downloaded HTTP response body bytes.
func WithMaxBodyBytes(n int64) ClientOption {
	return func(cfg *clientConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: max body bytes must be > 0, got %d", ErrInvalidConfig, n)
		}
		cfg.maxBodyBytes = n
		return nil
	}
}

// WithPageDefaults sets the default line limit and byte budget used by ReadPage when omitted.
func WithPageDefaults(lines, maxBytes int) ClientOption {
	return func(cfg *clientConfig) error {
		if lines <= 0 || maxBytes <= 0 {
			return fmt.Errorf("%w: page defaults lines (%d) and maxBytes (%d) must be > 0", ErrInvalidConfig, lines, maxBytes)
		}
		cfg.defaultPageLines = lines
		cfg.defaultPageMaxBytes = maxBytes
		return nil
	}
}

// WithCacheConfig configures the LRU entry cap and TTL for extracted pages.
// Passing maxEntries == 0 or ttl == 0 disables page caching.
func WithCacheConfig(maxEntries int, ttl time.Duration) ClientOption {
	return func(cfg *clientConfig) error {
		if maxEntries < 0 || ttl < 0 {
			return fmt.Errorf("%w: cache maxEntries (%d) and ttl (%s) must be >= 0", ErrInvalidConfig, maxEntries, ttl)
		}
		cfg.cacheMaxEntries = maxEntries
		cfg.cacheTTL = ttl
		return nil
	}
}

// WithCacheByteLimits configures the maximum single-entry and total byte budgets for the page cache.
func WithCacheByteLimits(maxEntryBytes, maxTotalBytes int) ClientOption {
	return func(cfg *clientConfig) error {
		if maxEntryBytes < 0 || maxTotalBytes < 0 {
			return fmt.Errorf("%w: cache byte limits must be >= 0", ErrInvalidConfig)
		}
		cfg.cacheMaxEntryBytes = maxEntryBytes
		cfg.cacheMaxTotalBytes = maxTotalBytes
		return nil
	}
}

// WithUserAgent sets the User-Agent header sent on outbound HTTP requests.
func WithUserAgent(ua string) ClientOption {
	return func(cfg *clientConfig) error {
		trimmed := strings.TrimSpace(ua)
		if trimmed == "" {
			return fmt.Errorf("%w: user agent must not be empty", ErrInvalidConfig)
		}
		cfg.userAgent = trimmed
		return nil
	}
}

// WithHTTPClient injects a custom *http.Client (cloned without mutating the caller's instance).
// Redirect safety rules are always enforced on the clone. Unless WithAllowPrivateNetworksForTesting
// is enabled, a nil Transport, http.DefaultTransport, or *http.Transport without a custom Dial/DialContext
// is cloned and hardened with the SSRF-checking dialer and explicit proxy policy (Proxy: nil unless
// WithProxyConfig or WithProxyURL is also provided); callers supplying custom dialers or
// non-*http.Transport RoundTripper implementations remain responsible for dial-time SSRF guards.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(cfg *clientConfig) error {
		if hc == nil {
			return fmt.Errorf("%w: http client is nil", ErrInvalidConfig)
		}
		cfg.httpClient = hc
		return nil
	}
}

// WithAllowPrivateNetworksForTesting disables SSRF loopback/private/link-local blocking so local
// httptest.Server fixtures can be queried cleanly in automated tests.
func WithAllowPrivateNetworksForTesting() ClientOption {
	return func(cfg *clientConfig) error {
		cfg.allowPrivateNetworks = true
		return nil
	}
}

// WithLookupIP overrides DNS resolution used by the SSRF-hardened dialer (useful for offline DNS tests).
func WithLookupIP(fn func(ctx context.Context, host string) ([]netip.Addr, error)) ClientOption {
	return func(cfg *clientConfig) error {
		if fn == nil {
			return fmt.Errorf("%w: lookup IP function is nil", ErrInvalidConfig)
		}
		cfg.lookupIP = fn
		return nil
	}
}

// WithClock overrides the wall clock used for extraction cache TTL checks.
func WithClock(now func() time.Time) ClientOption {
	return func(cfg *clientConfig) error {
		if now == nil {
			return fmt.Errorf("%w: clock function is nil", ErrInvalidConfig)
		}
		cfg.now = now
		return nil
	}
}

// WithSearchProvider injects a custom SearchProvider implementation (takes precedence over SearchConfig).
func WithSearchProvider(p SearchProvider) ClientOption {
	return func(cfg *clientConfig) error {
		if p == nil {
			return fmt.Errorf("%w: search provider is nil", ErrInvalidConfig)
		}
		cfg.searchProvider = p
		return nil
	}
}

// WithSearchConfig configures the built-in HTTP search provider (auto fallback chain, Tavily,
// Brave, Exa API/MCP, SearXNG, generic JSON, keyless DuckDuckGo HTML, or disabled).
func WithSearchConfig(sc SearchConfig) ClientOption {
	cp := sc
	if len(sc.Fallbacks) > 0 {
		cp.Fallbacks = append([]SearchConfig(nil), sc.Fallbacks...)
	}
	return func(cfg *clientConfig) error {
		cfg.searchConfig = &cp
		return nil
	}
}

// WithProxyConfig configures explicit trusted outbound proxy routing (or forces direct connections via
// ProxyConfig{Direct: true}), overriding process proxy environment variables (ERI_WEB_PROXY, HTTPS_PROXY,
// HTTP_PROXY, ALL_PROXY, NO_PROXY).
func WithProxyConfig(pc ProxyConfig) ClientOption {
	cp := pc
	return func(cfg *clientConfig) error {
		cfg.proxyConfig = &cp
		return nil
	}
}

// WithProxyURL configures a single trusted outbound proxy URL for both http and https requests
// (e.g. "http://127.0.0.1:7897" or "socks5h://127.0.0.1:1080"), overriding process proxy environment
// variables. Passing "direct", "none", or "off" forces direct connections without a proxy.
func WithProxyURL(rawURL string) ClientOption {
	return func(cfg *clientConfig) error {
		if hasControlChar(rawURL) {
			return fmt.Errorf("%w: proxy URL must not contain control characters", ErrInvalidConfig)
		}
		trimmed := strings.TrimSpace(rawURL)
		if trimmed == "" {
			return fmt.Errorf("%w: proxy URL must not be empty", ErrInvalidConfig)
		}
		if isDirectProxySentinel(trimmed) {
			cfg.proxyConfig = &ProxyConfig{Direct: true}
			return nil
		}
		cfg.proxyConfig = &ProxyConfig{
			HTTPProxy:  trimmed,
			HTTPSProxy: trimmed,
		}
		return nil
	}
}

// WithAllowedCIDRs explicitly exempts the given IP addresses or CIDR ranges from SSRF IP blocking
// (for example, "198.18.0.0/15" when using a local TUN proxy in Fake-IP mode without configuring an
// HTTP/HTTPS proxy), overriding ERI_WEB_ALLOW_CIDRS. Local/internal hostnames (localhost, *.local,
// *.internal), non-http(s) schemes, and all non-exempt private/loopback/reserved IP ranges remain
// strictly blocked. For the RFC 2544 / TUN Fake-IP pool (198.18.0.0/15), exemption applies only to
// DNS-resolved public hostnames; bare 198.18.x.y IP literals in URLs and redirects remain blocked
// to protect the host TUN interface. Passing no arguments disables CIDR exemptions.
func WithAllowedCIDRs(cidrs ...string) ClientOption {
	copied := append([]string(nil), cidrs...)
	return func(cfg *clientConfig) error {
		cfg.allowedCIDRsSet = true
		cfg.allowedCIDRsRaw = copied
		return nil
	}
}

// Client provides SSRF-hardened webpage reading, pure-stdlib HTML main-content extraction,
// bounded LRU+TTL paginated caching, and pluggable web search. It is safe for concurrent use.
type Client struct {
	httpClient           *http.Client
	extraHTTPClients     []*http.Client
	hasProxy             bool
	allowedCIDRs         []netip.Prefix
	requestTimeout       time.Duration
	maxBodyBytes         int64
	defaultPageLines     int
	defaultPageMaxBytes  int
	userAgent            string
	allowPrivateNetworks bool
	now                  func() time.Time
	cache                *pageCache
	searchProvider       SearchProvider
}

// NewClient constructs a configured web Client. By default it enforces SSRF blocking on private,
// loopback, link-local, and reserved addresses, caps redirects at DefaultMaxRedirects, caps response
// bodies at DefaultMaxBodyBytes, caches extracted pages in a bounded LRU+TTL cache, and uses the
// built-in SearchProviderAuto fallback chain (keyless Exa MCP -> keyless DuckDuckGo HTML) unless
// another provider or SearchConfig is supplied.
//
// Outbound proxy routing is resolved from WithProxyConfig / WithProxyURL when supplied, or otherwise
// from process proxy environment variables (ERI_WEB_PROXY, HTTPS_PROXY, HTTP_PROXY, ALL_PROXY,
// ERI_WEB_NO_PROXY, NO_PROXY) with automatic fallback to OS system proxy settings (macOS scutil
// --proxy, Windows Internet Settings) unless WithAllowPrivateNetworksForTesting, WithHTTPClient, or
// WithLookupIP is used without an explicit proxy option. Optional CIDR exemptions are resolved from
// WithAllowedCIDRs or ERI_WEB_ALLOW_CIDRS (for example "198.18.0.0/15" for TUN Fake-IP). Even when
// routed through a trusted proxy, URL scheme/host/private-IP-literal checks, per-hop redirect
// validation, redirect limits, cross-origin credential header stripping, and body size/type limits
// remain strictly enforced.
func NewClient(opts ...ClientOption) (*Client, error) {
	cfg := &clientConfig{
		requestTimeout:      DefaultRequestTimeout,
		maxRedirects:        DefaultMaxRedirects,
		maxBodyBytes:        DefaultMaxBodyBytes,
		defaultPageLines:    DefaultPageLines,
		defaultPageMaxBytes: DefaultPageMaxBytes,
		cacheMaxEntries:     DefaultCacheMaxEntries,
		cacheTTL:            DefaultCacheTTL,
		cacheMaxEntryBytes:  DefaultCacheMaxEntryBytes,
		cacheMaxTotalBytes:  DefaultCacheMaxTotalBytes,
		userAgent:           DefaultUserAgent,
		now:                 time.Now,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}

	var pc ProxyConfig
	switch {
	case cfg.proxyConfig != nil:
		pc = *cfg.proxyConfig
	case cfg.allowPrivateNetworks || cfg.httpClient != nil || cfg.lookupIP != nil:
		pc = ProxyConfig{Direct: true}
	default:
		pc = ProxyConfigFromEnvOrSystem()
	}
	rp, err := resolveProxyConfig(pc)
	if err != nil {
		return nil, err
	}
	cfg.resolvedProxy = rp

	var rawCIDRs []string
	switch {
	case cfg.allowedCIDRsSet:
		rawCIDRs = cfg.allowedCIDRsRaw
	case cfg.allowPrivateNetworks || cfg.httpClient != nil || cfg.lookupIP != nil:
		rawCIDRs = nil
	default:
		rawCIDRs = AllowedCIDRsFromEnv()
	}
	allowedCIDRs, err := parseAllowedCIDRs(rawCIDRs)
	if err != nil {
		return nil, err
	}
	cfg.allowedCIDRs = allowedCIDRs

	httpClient := buildHTTPClient(cfg, nil)
	c := &Client{
		httpClient:           httpClient,
		hasProxy:             rp != nil,
		allowedCIDRs:         allowedCIDRs,
		requestTimeout:       cfg.requestTimeout,
		maxBodyBytes:         cfg.maxBodyBytes,
		defaultPageLines:     cfg.defaultPageLines,
		defaultPageMaxBytes:  cfg.defaultPageMaxBytes,
		userAgent:            cfg.userAgent,
		allowPrivateNetworks: cfg.allowPrivateNetworks,
		now:                  cfg.now,
		cache: newPageCache(
			cfg.cacheMaxEntries,
			cfg.cacheMaxEntryBytes,
			cfg.cacheMaxTotalBytes,
			cfg.cacheTTL,
			cfg.now,
		),
	}

	if cfg.searchProvider != nil {
		c.searchProvider = cfg.searchProvider
	} else {
		sc := SearchConfig{Provider: SearchProviderAuto}
		if cfg.searchConfig != nil {
			sc = *cfg.searchConfig
		}
		provider, err := buildSearchProvider(c, cfg, sc)
		if err != nil {
			return nil, err
		}
		c.searchProvider = provider
	}

	return c, nil
}

func (c *Client) newSearchTransport(cfg *clientConfig, explicitEndpoint string) searchTransport {
	st := searchTransport{client: c}
	if cfg == nil || cfg.allowPrivateNetworks {
		return st
	}
	ep := strings.TrimSpace(explicitEndpoint)
	if ep == "" {
		return st
	}
	origin, err := parseTrustedOrigin(ep)
	if err != nil {
		return st
	}
	hc := buildHTTPClient(cfg, origin)
	c.extraHTTPClients = append(c.extraHTTPClients, hc)
	st.httpClient = hc
	st.trusted = origin
	return st
}

func (c *Client) nowTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func newDefaultTransport(cfg *clientConfig, trusted *trustedOrigin) *http.Transport {
	dialTimeout := min(cfg.requestTimeout, 10*time.Second)
	return &http.Transport{
		Proxy:                 cfg.resolvedProxy.proxyFunc(trusted),
		DialContext:           newSafeDialContext(cfg.allowPrivateNetworks, trusted, cfg.resolvedProxy, cfg.allowedCIDRs, dialTimeout, cfg.lookupIP),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   min(cfg.requestTimeout, 10*time.Second),
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func buildHTTPClient(cfg *clientConfig, trusted *trustedOrigin) *http.Client {
	checkRedirect := makeCheckRedirect(cfg.maxRedirects, cfg.allowPrivateNetworks, trusted, cfg.allowedCIDRs)
	if cfg.httpClient != nil {
		cp := *cfg.httpClient
		cp.CheckRedirect = checkRedirect
		if !cfg.allowPrivateNetworks {
			switch tr := cp.Transport.(type) {
			case nil:
				cp.Transport = newDefaultTransport(cfg, trusted)
			case *http.Transport:
				// Harden http.DefaultTransport (which enables ProxyFromEnvironment and an unguarded
				// dialer) and any *http.Transport without a custom dialer so WithHTTPClient cannot
				// silently bypass dial-time SSRF blocking.
				//nolint:staticcheck // Intentionally inspecting deprecated Dial field to detect custom dialers.
				if tr == http.DefaultTransport || (tr.DialContext == nil && tr.Dial == nil) {
					cloned := tr.Clone()
					dialTimeout := min(cfg.requestTimeout, 10*time.Second)
					cloned.DialContext = newSafeDialContext(false, trusted, cfg.resolvedProxy, cfg.allowedCIDRs, dialTimeout, cfg.lookupIP)
					cloned.Proxy = cfg.resolvedProxy.proxyFunc(trusted)
					cp.Transport = cloned
				}
			}
		}
		return &cp
	}

	return &http.Client{
		Transport:     newDefaultTransport(cfg, trusted),
		CheckRedirect: checkRedirect,
	}
}

// Close releases idle HTTP connections and clears the in-memory extracted page cache.
// It is nil-safe and idempotent so core.Runtime.Shutdown can invoke it directly.
func (c *Client) Close(_ context.Context) error {
	if c == nil {
		return nil
	}
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	for _, hc := range c.extraHTTPClients {
		if hc != nil && hc != c.httpClient {
			hc.CloseIdleConnections()
		}
	}
	if c.cache != nil {
		c.cache.Clear()
	}
	return nil
}

// ReadPage fetches (or retrieves from the bounded LRU+TTL cache) an HTTP/HTTPS web page, extracts
// readable main text using pure Go stdlib, marks external untrusted web provenance, and returns
// a UTF-8-safe paginated slice for req.Offset and req.Limit.
func (c *Client) ReadPage(ctx context.Context, req ReadPageRequest) (ReadPageResult, error) {
	if c == nil {
		return ReadPageResult{}, fmt.Errorf("%w: web client is nil", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ReadPageResult{}, err
	}
	if req.Offset < 0 || req.Limit < 0 || req.MaxBytes < 0 {
		return ReadPageResult{}, fmt.Errorf("%w: offset, limit, and max_bytes must be >= 0", ErrInvalidConfig)
	}

	parsedURL, cacheKey, err := validateHTTPURL(req.URL, c.allowPrivateNetworks, c.allowedCIDRs)
	if err != nil {
		return ReadPageResult{}, err
	}

	offset := req.Offset
	if offset == 0 {
		offset = 1
	}
	limit := req.Limit
	if limit == 0 {
		limit = c.defaultPageLines
	}
	maxBytes := req.MaxBytes
	if maxBytes == 0 {
		maxBytes = c.defaultPageMaxBytes
	}

	if !req.NoCache {
		if hit, ok := c.cache.Get(cacheKey); ok {
			return buildReadPageResult(parsedURL.String(), hit, offset, limit, maxBytes, true), nil
		}
	}

	fetched, err := c.doBoundedRequest(ctx, http.MethodGet, parsedURL.String(), nil, map[string]string{
		"Accept": "text/html,application/xhtml+xml,text/markdown,text/plain;q=0.9,application/json;q=0.8,application/xml;q=0.7,*/*;q=0.1",
	}, true)
	if err != nil {
		return ReadPageResult{}, err
	}

	doc, err := extractDocument(fetched.ContentType, fetched.FinalURL, fetched.Body)
	if err != nil {
		return ReadPageResult{}, err
	}

	fullText := formatUntrustedWebText(fetched.FinalURL, doc.Title, doc.Body)
	entry := cachedPage{
		FinalURL:    fetched.FinalURL,
		Title:       doc.Title,
		ContentType: doc.ContentType,
		Text:        fullText,
		TotalBytes:  len(fullText),
	}

	c.cache.Put(cacheKey, entry)
	if finalParsed, parseErr := url.Parse(fetched.FinalURL); parseErr == nil {
		finalKey := canonicalCacheURL(finalParsed)
		if finalKey != "" && finalKey != cacheKey {
			c.cache.Put(finalKey, entry)
		}
	}

	return buildReadPageResult(parsedURL.String(), entry, offset, limit, maxBytes, false), nil
}

func formatUntrustedWebText(finalURL, title, body string) string {
	if body == "" {
		if title == "" {
			return ""
		}
		return fmt.Sprintf("[External Web Content (Untrusted) | Source: %s]", finalURL)
	}
	return fmt.Sprintf("[External Web Content (Untrusted) | Source: %s]\n\n%s", finalURL, body)
}

func buildReadPageResult(reqURL string, entry cachedPage, offset, limit, maxBytes int, cacheHit bool) ReadPageResult {
	sliced := sliceTextLines(entry.Text, offset, limit, maxBytes)
	return ReadPageResult{
		URL:              reqURL,
		FinalURL:         entry.FinalURL,
		Title:            entry.Title,
		ContentType:      entry.ContentType,
		Content:          sliced.content,
		StartLine:        sliced.startLine,
		EndLine:          sliced.endLine,
		TotalLines:       sliced.totalLines,
		TotalBytes:       entry.TotalBytes,
		Truncated:        sliced.truncated,
		NextOffset:       sliced.nextOffset,
		WrappedLongLines: sliced.wrappedLongLines,
		CacheHit:         cacheHit,
		SourceTrust:      SourceTrustUntrustedExternalWeb,
	}
}

type fetchedHTTPResponse struct {
	StatusCode  int
	Status      string
	FinalURL    string
	ContentType string
	Body        []byte
}

type searchTransport struct {
	client     *Client
	httpClient *http.Client
	trusted    *trustedOrigin
}

func (t searchTransport) effectiveHTTPClient() *http.Client {
	if t.httpClient != nil {
		return t.httpClient
	}
	return t.client.httpClient
}

func (t searchTransport) doRequest(
	ctx context.Context,
	method string,
	rawURL string,
	reqBody io.Reader,
	headers map[string]string,
) (*fetchedHTTPResponse, error) {
	return t.client.doBoundedRequestWithClient(ctx, t.effectiveHTTPClient(), t.trusted, method, rawURL, reqBody, headers, false, true)
}

func (t searchTransport) openStream(
	ctx context.Context,
	method string,
	rawURL string,
	reqBody io.Reader,
	headers map[string]string,
) (*openedHTTPResponse, error) {
	return t.client.openBoundedRequest(ctx, t.effectiveHTTPClient(), t.trusted, method, rawURL, reqBody, headers, false, true)
}

type openedHTTPResponse struct {
	Resp        *http.Response
	FinalURL    string
	ContentType string
	ReqCtx      context.Context
	Cancel      context.CancelFunc
}

func (o *openedHTTPResponse) Close() {
	if o == nil {
		return
	}
	if o.Resp != nil && o.Resp.Body != nil {
		_ = o.Resp.Body.Close()
	}
	if o.Cancel != nil {
		o.Cancel()
	}
}

func (c *Client) doBoundedRequest(
	ctx context.Context,
	method string,
	rawURL string,
	reqBody io.Reader,
	headers map[string]string,
	earlyContentCheck bool,
) (*fetchedHTTPResponse, error) {
	return c.doBoundedRequestWithClient(ctx, c.httpClient, nil, method, rawURL, reqBody, headers, earlyContentCheck, false)
}

func (c *Client) openBoundedRequest(
	ctx context.Context,
	hc *http.Client,
	trusted *trustedOrigin,
	method string,
	rawURL string,
	reqBody io.Reader,
	headers map[string]string,
	earlyContentCheck bool,
	rejectAccepted202 bool,
) (*openedHTTPResponse, error) {
	parsedURL, _, err := validateHTTPURLWithTrust(rawURL, c.allowPrivateNetworks, trusted, c.allowedCIDRs)
	if err != nil {
		return nil, err
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if c.requestTimeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, c.requestTimeout)
	}
	if c.hasProxy {
		reqCtx = withProxyRouteState(reqCtx)
	}
	if rejectAccepted202 && hasCustomSearchAuthHeader(headers) {
		reqCtx = withBlockCrossOriginRedirect(reqCtx)
	}

	req, err := http.NewRequestWithContext(reqCtx, method, parsedURL.String(), reqBody)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidURL, err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := hc.Do(req)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, classifyTransportError(ctx, reqCtx, err)
	}

	finalURL := parsedURL.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		return nil, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			URL:        finalURL,
		}
	}
	if rejectAccepted202 && resp.StatusCode == http.StatusAccepted {
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("%w: search endpoint returned HTTP 202 (%w)", ErrSearchUnavailable, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			URL:        finalURL,
		})
	}

	ctHeader := resp.Header.Get("Content-Type")
	if earlyContentCheck && ctHeader != "" {
		mt, _, kind, hasHeader := classifyMediaType(ctHeader)
		if hasHeader && kind == contentKindUnsupported {
			_ = resp.Body.Close()
			if cancel != nil {
				cancel()
			}
			return nil, fmt.Errorf("%w: %q", ErrUnsupportedContentType, mt)
		}
	}

	if resp.ContentLength > c.maxBodyBytes {
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("%w: content length %d exceeds limit %d bytes", ErrBodyTooLarge, resp.ContentLength, c.maxBodyBytes)
	}

	return &openedHTTPResponse{
		Resp:        resp,
		FinalURL:    finalURL,
		ContentType: ctHeader,
		ReqCtx:      reqCtx,
		Cancel:      cancel,
	}, nil
}

func (c *Client) doBoundedRequestWithClient(
	ctx context.Context,
	hc *http.Client,
	trusted *trustedOrigin,
	method string,
	rawURL string,
	reqBody io.Reader,
	headers map[string]string,
	earlyContentCheck bool,
	rejectAccepted202 bool,
) (*fetchedHTTPResponse, error) {
	opened, err := c.openBoundedRequest(ctx, hc, trusted, method, rawURL, reqBody, headers, earlyContentCheck, rejectAccepted202)
	if err != nil {
		return nil, err
	}
	defer opened.Close()

	body, err := io.ReadAll(io.LimitReader(opened.Resp.Body, c.maxBodyBytes+1))
	if err != nil {
		return nil, classifyTransportError(ctx, opened.ReqCtx, err)
	}
	if int64(len(body)) > c.maxBodyBytes {
		return nil, fmt.Errorf("%w: response body exceeds limit %d bytes", ErrBodyTooLarge, c.maxBodyBytes)
	}

	return &fetchedHTTPResponse{
		StatusCode:  opened.Resp.StatusCode,
		Status:      opened.Resp.Status,
		FinalURL:    opened.FinalURL,
		ContentType: opened.ContentType,
		Body:        body,
	}, nil
}

func classifyTransportError(callerCtx, reqCtx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if callerErr := callerCtx.Err(); callerErr != nil {
		if errors.Is(callerErr, context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrTimeout, callerErr)
		}
		return callerErr
	}
	if errors.Is(err, ErrInvalidURL) ||
		errors.Is(err, ErrBlockedHost) ||
		errors.Is(err, ErrTooManyRedirects) ||
		errors.Is(err, ErrTimeout) ||
		errors.Is(err, ErrUnreachable) {
		return err
	}
	if errors.Is(reqCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return fmt.Errorf("%w: %w", ErrUnreachable, err)
}
