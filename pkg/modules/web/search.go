package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultSearchMaxResults is the default number of hits returned when SearchRequest.MaxResults <= 0.
	DefaultSearchMaxResults = 5
	// MaxSearchResults is the upper bound on hits returned per Search call.
	MaxSearchResults = 20

	// DefaultTavilyEndpoint is the default Tavily JSON search API endpoint.
	DefaultTavilyEndpoint = "https://api.tavily.com/search"
	// DefaultBraveEndpoint is the default Brave Web Search JSON API endpoint.
	DefaultBraveEndpoint = "https://api.search.brave.com/res/v1/web/search"
	// DefaultDuckDuckGoBaseURL is the default keyless DuckDuckGo HTML search endpoint.
	DefaultDuckDuckGoBaseURL = "https://html.duckduckgo.com/html/"

	// EnvSearchProvider overrides the built-in web search provider name (tavily, brave, searxng, json, duckduckgo, disabled).
	EnvSearchProvider = "ERI_WEB_SEARCH_PROVIDER"
	// EnvSearchEndpoint overrides the HTTP endpoint/base URL of the selected search provider.
	EnvSearchEndpoint = "ERI_WEB_SEARCH_ENDPOINT"
	// EnvSearchAPIKey supplies a generic search API key read from the environment.
	//nolint:gosec // Environment variable name constant, not a hardcoded credential.
	EnvSearchAPIKey = "ERI_WEB_SEARCH_API_KEY"
	// EnvTavilyAPIKey supplies the Tavily search API key read from the environment.
	//nolint:gosec // Environment variable name constant, not a hardcoded credential.
	EnvTavilyAPIKey = "TAVILY_API_KEY"
	// EnvBraveAPIKey supplies the Brave Web Search subscription key read from the environment.
	//nolint:gosec // Environment variable name constant, not a hardcoded credential.
	EnvBraveAPIKey = "BRAVE_API_KEY"
	// EnvSearXNGURL supplies a self-hosted SearXNG base URL read from the environment.
	EnvSearXNGURL = "SEARXNG_URL"
)

// SearchProviderKind identifies a built-in HTTP search provider backend.
type SearchProviderKind string

const (
	// SearchProviderAuto resolves the provider from SearchConfig credentials/endpoint, falling back to DuckDuckGo HTML.
	SearchProviderAuto SearchProviderKind = ""
	// SearchProviderTavily uses the Tavily JSON POST search API.
	SearchProviderTavily SearchProviderKind = "tavily"
	// SearchProviderBrave uses the Brave Web Search JSON GET API.
	SearchProviderBrave SearchProviderKind = "brave"
	// SearchProviderSearXNG uses a SearXNG JSON GET endpoint (?q=...&format=json).
	SearchProviderSearXNG SearchProviderKind = "searxng"
	// SearchProviderJSON uses a generic JSON GET search endpoint (?q=...&count=...).
	SearchProviderJSON SearchProviderKind = "json"
	// SearchProviderDuckDuckGo uses the keyless DuckDuckGo HTML/Lite search parser.
	SearchProviderDuckDuckGo SearchProviderKind = "duckduckgo"
	// SearchProviderDisabled explicitly disables web search so Search returns ErrSearchUnavailable.
	SearchProviderDisabled SearchProviderKind = "disabled"
)

// SearchConfig configures the built-in HTTP search backend selected by WithSearchConfig.
type SearchConfig struct {
	Provider     SearchProviderKind
	Endpoint     string // Base URL override (e.g. local httptest.Server URL or self-hosted SearXNG).
	APIKey       string // Optional API key for Tavily, Brave, or authenticated JSON endpoints.
	HeaderName   string // Optional custom authentication header for SearchProviderJSON (default: Authorization).
	HeaderPrefix string // Optional prefix prepended to APIKey in HeaderName (default: "Bearer " when HeaderName is empty).
}

// SearchConfigFromEnv builds a SearchConfig from standard process environment variables.
func SearchConfigFromEnv() SearchConfig {
	return SearchConfigFromEnvWithLookup(os.Getenv)
}

// SearchConfigFromEnvWithLookup builds a SearchConfig using a custom environment lookup function.
func SearchConfigFromEnvWithLookup(lookup func(string) string) SearchConfig {
	if lookup == nil {
		return SearchConfig{Provider: SearchProviderDuckDuckGo}
	}
	get := func(k string) string { return strings.TrimSpace(lookup(k)) }

	rawProvider := SearchProviderKind(strings.ToLower(get(EnvSearchProvider)))
	endpoint := get(EnvSearchEndpoint)
	genericKey := get(EnvSearchAPIKey)
	tavilyKey := get(EnvTavilyAPIKey)
	braveKey := get(EnvBraveAPIKey)
	searxURL := get(EnvSearXNGURL)

	switch rawProvider {
	case SearchProviderDisabled:
		return SearchConfig{Provider: SearchProviderDisabled}
	case SearchProviderTavily:
		return SearchConfig{
			Provider: SearchProviderTavily,
			Endpoint: endpoint,
			APIKey:   cmp.Or(genericKey, tavilyKey),
		}
	case SearchProviderBrave:
		return SearchConfig{
			Provider: SearchProviderBrave,
			Endpoint: endpoint,
			APIKey:   cmp.Or(genericKey, braveKey),
		}
	case SearchProviderSearXNG:
		return SearchConfig{
			Provider: SearchProviderSearXNG,
			Endpoint: cmp.Or(endpoint, searxURL),
			APIKey:   genericKey,
		}
	case SearchProviderJSON:
		return SearchConfig{
			Provider: SearchProviderJSON,
			Endpoint: endpoint,
			APIKey:   genericKey,
		}
	case SearchProviderDuckDuckGo:
		return SearchConfig{
			Provider: SearchProviderDuckDuckGo,
			Endpoint: endpoint,
		}
	case SearchProviderAuto:
		switch {
		case tavilyKey != "":
			return SearchConfig{Provider: SearchProviderTavily, Endpoint: endpoint, APIKey: tavilyKey}
		case braveKey != "":
			return SearchConfig{Provider: SearchProviderBrave, Endpoint: endpoint, APIKey: braveKey}
		case searxURL != "":
			return SearchConfig{Provider: SearchProviderSearXNG, Endpoint: searxURL, APIKey: genericKey}
		case endpoint != "":
			return SearchConfig{Provider: SearchProviderJSON, Endpoint: endpoint, APIKey: genericKey}
		default:
			return SearchConfig{Provider: SearchProviderDuckDuckGo}
		}
	default:
		// Preserve unrecognized provider names so NewClient reports ErrInvalidConfig explicitly.
		return SearchConfig{
			Provider: rawProvider,
			Endpoint: endpoint,
			APIKey:   genericKey,
		}
	}
}

// SearchRequest describes a web search query with optional domain filters and result limits.
// Fields align 1:1 with pkg/tools.SearchWebRequest for thin Wave 2 host adaptation.
type SearchRequest struct {
	SessionID      string
	Query          string
	MaxResults     int
	AllowedDomains []string
	BlockedDomains []string
	Recency        string
}

// SearchHit describes one traceable search result item.
// Fields align 1:1 with pkg/tools.SearchHit.
type SearchHit struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Snippet     string `json:"snippet,omitempty"`
	Source      string `json:"source,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
}

// SearchResult returns filtered search hits, provider attribution, and untrusted source metadata.
type SearchResult struct {
	Query       string      `json:"query"`
	Provider    string      `json:"provider"`
	Hits        []SearchHit `json:"hits"`
	SourceTrust string      `json:"source_trust"`
}

// SearchProvider executes a web search against an upstream search backend.
type SearchProvider interface {
	Name() string
	Search(ctx context.Context, req SearchRequest) ([]SearchHit, error)
}

// Search executes req through the configured SearchProvider, applies AllowedDomains / BlockedDomains
// filtering and deduplication, clamps the result count, and returns traceable untrusted web results.
func (c *Client) Search(ctx context.Context, req SearchRequest) (SearchResult, error) {
	if c == nil {
		return SearchResult{}, fmt.Errorf("%w: web client is nil", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SearchResult{}, err
	}
	if c.searchProvider == nil {
		return SearchResult{}, fmt.Errorf("%w: search provider is disabled", ErrSearchUnavailable)
	}

	query, err := normalizeQuery(req.Query)
	if err != nil {
		return SearchResult{}, err
	}
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = DefaultSearchMaxResults
	}
	if maxResults > MaxSearchResults {
		maxResults = MaxSearchResults
	}

	allowed := normalizeDomains(req.AllowedDomains)
	blocked := normalizeDomains(req.BlockedDomains)
	recency := strings.ToLower(strings.TrimSpace(req.Recency))

	fetchCount := maxResults
	if len(allowed) > 0 || len(blocked) > 0 {
		fetchCount = min(maxResults*3, MaxSearchResults)
	}

	rawHits, err := c.searchProvider.Search(ctx, SearchRequest{
		SessionID:      req.SessionID,
		Query:          query,
		MaxResults:     fetchCount,
		AllowedDomains: allowed,
		BlockedDomains: blocked,
		Recency:        recency,
	})
	if err != nil {
		return SearchResult{}, err
	}

	filtered := filterAndTrimHits(rawHits, allowed, blocked, maxResults)
	return SearchResult{
		Query:       query,
		Provider:    c.searchProvider.Name(),
		Hits:        filtered,
		SourceTrust: SourceTrustUntrustedExternalWeb,
	}, nil
}

func normalizeQuery(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: search query must be valid UTF-8", ErrInvalidConfig)
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: search query must not contain control characters", ErrInvalidConfig)
		}
	}
	q := strings.Join(strings.Fields(raw), " ")
	if q == "" {
		return "", fmt.Errorf("%w: search query is required", ErrInvalidConfig)
	}
	return q, nil
}

func normalizeDomains(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimPrefix(d, "*.")
		d = strings.TrimPrefix(d, ".")
		d = strings.TrimSuffix(d, ".")
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out
}

func domainMatches(host, pattern string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	p := strings.ToLower(strings.TrimSuffix(pattern, "."))
	if h == "" || p == "" {
		return false
	}
	return h == p || strings.HasSuffix(h, "."+p)
}

func matchesDomainFilters(host string, allowed, blocked []string) bool {
	for _, b := range blocked {
		if domainMatches(host, b) {
			return false
		}
	}
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		if domainMatches(host, a) {
			return true
		}
	}
	return false
}

func filterAndTrimHits(hits []SearchHit, allowed, blocked []string, maxResults int) []SearchHit {
	out := make([]SearchHit, 0, min(len(hits), maxResults))
	seenURLs := make(map[string]struct{}, len(hits))
	for _, h := range hits {
		if len(out) >= maxResults {
			break
		}
		trimmedURL := strings.TrimSpace(h.URL)
		if trimmedURL == "" {
			continue
		}
		u, err := url.Parse(trimmedURL)
		if err != nil {
			continue
		}
		scheme := strings.ToLower(u.Scheme)
		if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
			continue
		}
		u.Scheme = scheme
		u.Host = strings.ToLower(u.Host)
		canonURL := u.String()
		if _, dup := seenURLs[canonURL]; dup {
			continue
		}

		host := strings.ToLower(u.Hostname())
		if !matchesDomainFilters(host, allowed, blocked) {
			continue
		}

		seenURLs[canonURL] = struct{}{}
		source := strings.TrimSpace(h.Source)
		if source == "" {
			source = host
		}
		out = append(out, SearchHit{
			Title:       strings.Join(strings.Fields(strings.TrimSpace(h.Title)), " "),
			URL:         canonURL,
			Snippet:     strings.Join(strings.Fields(strings.TrimSpace(h.Snippet)), " "),
			Source:      source,
			PublishedAt: strings.TrimSpace(h.PublishedAt),
		})
	}
	return out
}

const maxUpstreamSiteDomains = 3

func applySiteOperators(query string, allowedDomains []string) string {
	if len(allowedDomains) == 0 || len(allowedDomains) > maxUpstreamSiteDomains {
		return query
	}
	if containsSiteOperator(query) {
		return query
	}
	if len(allowedDomains) == 1 {
		return query + " site:" + allowedDomains[0]
	}
	clauses := make([]string, len(allowedDomains))
	for i, d := range allowedDomains {
		clauses[i] = "site:" + d
	}
	return query + " (" + strings.Join(clauses, " OR ") + ")"
}

func containsSiteOperator(query string) bool {
	lower := strings.ToLower(query)
	idx := 0
	for {
		pos := strings.Index(lower[idx:], "site:")
		if pos < 0 {
			return false
		}
		abs := idx + pos
		if abs == 0 || lower[abs-1] == ' ' || lower[abs-1] == '\t' || lower[abs-1] == '(' || lower[abs-1] == '-' {
			return true
		}
		idx = abs + len("site:")
	}
}

func buildSearchProvider(c *Client, sc SearchConfig) (SearchProvider, error) {
	kind := SearchProviderKind(strings.ToLower(strings.TrimSpace(string(sc.Provider))))
	if kind == SearchProviderAuto {
		switch {
		case sc.Endpoint != "" && sc.APIKey != "":
			kind = SearchProviderJSON
		case sc.Endpoint != "":
			kind = SearchProviderSearXNG
		default:
			kind = SearchProviderDuckDuckGo
		}
	}

	switch kind {
	case SearchProviderDisabled:
		return nil, nil
	case SearchProviderTavily:
		return &tavilySearchProvider{
			client:   c,
			endpoint: cmp.Or(strings.TrimSpace(sc.Endpoint), DefaultTavilyEndpoint),
			apiKey:   strings.TrimSpace(sc.APIKey),
		}, nil
	case SearchProviderBrave:
		return &braveSearchProvider{
			client:   c,
			endpoint: cmp.Or(strings.TrimSpace(sc.Endpoint), DefaultBraveEndpoint),
			apiKey:   strings.TrimSpace(sc.APIKey),
		}, nil
	case SearchProviderSearXNG:
		return &genericJSONSearchProvider{
			name:         string(SearchProviderSearXNG),
			client:       c,
			endpoint:     strings.TrimSpace(sc.Endpoint),
			apiKey:       strings.TrimSpace(sc.APIKey),
			headerName:   strings.TrimSpace(sc.HeaderName),
			headerPrefix: sc.HeaderPrefix,
			isSearXNG:    true,
		}, nil
	case SearchProviderJSON:
		return &genericJSONSearchProvider{
			name:         string(SearchProviderJSON),
			client:       c,
			endpoint:     strings.TrimSpace(sc.Endpoint),
			apiKey:       strings.TrimSpace(sc.APIKey),
			headerName:   strings.TrimSpace(sc.HeaderName),
			headerPrefix: sc.HeaderPrefix,
		}, nil
	case SearchProviderDuckDuckGo:
		return &duckDuckGoHTMLProvider{
			client:  c,
			baseURL: cmp.Or(strings.TrimSpace(sc.Endpoint), DefaultDuckDuckGoBaseURL),
		}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported search provider %q", ErrInvalidConfig, sc.Provider)
	}
}

// --- Built-in Tavily JSON provider ---

type tavilySearchProvider struct {
	client   *Client
	endpoint string
	apiKey   string
}

func (p *tavilySearchProvider) Name() string { return string(SearchProviderTavily) }

func (p *tavilySearchProvider) Search(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	if p.apiKey == "" {
		return nil, fmt.Errorf("%w: tavily API key is not configured", ErrSearchUnavailable)
	}
	payload := map[string]any{
		"api_key":     p.apiKey,
		"query":       req.Query,
		"max_results": req.MaxResults,
	}
	if len(req.AllowedDomains) > 0 {
		payload["include_domains"] = req.AllowedDomains
	}
	if len(req.BlockedDomains) > 0 {
		payload["exclude_domains"] = req.BlockedDomains
	}
	if days := recencyToDays(req.Recency); days > 0 {
		payload["days"] = days
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode tavily search request: %w", err)
	}
	resp, err := p.client.doSearchRequest(ctx, http.MethodPost, p.endpoint, bytes.NewReader(bodyBytes), map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "application/json",
		"Authorization": "Bearer " + p.apiKey,
	})
	if err != nil {
		return nil, err
	}
	return parseGenericJSONSearchResponse(resp.Body)
}

func recencyToDays(recency string) int {
	switch recency {
	case "day":
		return 1
	case "week":
		return 7
	case "month":
		return 30
	case "year":
		return 365
	default:
		return 0
	}
}

// --- Built-in Brave JSON provider ---

type braveSearchProvider struct {
	client   *Client
	endpoint string
	apiKey   string
}

func (p *braveSearchProvider) Name() string { return string(SearchProviderBrave) }

func (p *braveSearchProvider) Search(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	if p.apiKey == "" {
		return nil, fmt.Errorf("%w: brave API key is not configured", ErrSearchUnavailable)
	}
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid brave search endpoint: %w", ErrInvalidURL, err)
	}
	q := u.Query()
	q.Set("q", applySiteOperators(req.Query, req.AllowedDomains))
	q.Set("count", strconv.Itoa(req.MaxResults))
	if freshness := recencyToBraveFreshness(req.Recency); freshness != "" {
		q.Set("freshness", freshness)
	}
	u.RawQuery = q.Encode()

	resp, err := p.client.doSearchRequest(ctx, http.MethodGet, u.String(), nil, map[string]string{
		"Accept":               "application/json",
		"X-Subscription-Token": p.apiKey,
	})
	if err != nil {
		return nil, err
	}
	return parseGenericJSONSearchResponse(resp.Body)
}

func recencyToBraveFreshness(recency string) string {
	switch recency {
	case "day":
		return "pd"
	case "week":
		return "pw"
	case "month":
		return "pm"
	case "year":
		return "py"
	default:
		return ""
	}
}

// --- Built-in SearXNG / Generic JSON provider ---

type genericJSONSearchProvider struct {
	name         string
	client       *Client
	endpoint     string
	apiKey       string
	headerName   string
	headerPrefix string
	isSearXNG    bool
}

func (p *genericJSONSearchProvider) Name() string { return p.name }

func (p *genericJSONSearchProvider) Search(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	if p.endpoint == "" {
		return nil, fmt.Errorf("%w: %s search endpoint is not configured", ErrSearchUnavailable, p.name)
	}
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid %s search endpoint: %w", ErrInvalidURL, p.name, err)
	}
	q := u.Query()
	if p.isSearXNG {
		q.Set("q", applySiteOperators(req.Query, req.AllowedDomains))
		q.Set("format", "json")
		if req.Recency != "" {
			q.Set("time_range", req.Recency)
		}
	} else {
		q.Set("q", req.Query)
		q.Set("count", strconv.Itoa(req.MaxResults))
		if req.Recency != "" {
			q.Set("recency", req.Recency)
		}
	}
	u.RawQuery = q.Encode()

	headers := map[string]string{
		"Accept": "application/json",
	}
	if p.apiKey != "" {
		headerName := p.headerName
		prefix := p.headerPrefix
		if headerName == "" {
			headerName = "Authorization"
			if prefix == "" {
				prefix = "Bearer "
			}
		}
		headers[headerName] = prefix + p.apiKey
	}

	resp, err := p.client.doSearchRequest(ctx, http.MethodGet, u.String(), nil, headers)
	if err != nil {
		return nil, err
	}
	return parseGenericJSONSearchResponse(resp.Body)
}

type genericJSONHit struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	Link          string `json:"link"`
	Snippet       string `json:"snippet"`
	Content       string `json:"content"`
	Description   string `json:"description"`
	Source        string `json:"source"`
	Engine        string `json:"engine"`
	PublishedAt   string `json:"published_at"`
	PublishedDate string `json:"published_date"`
	PubDateCamel  string `json:"publishedDate"`
	PageAge       string `json:"page_age"`
	Age           string `json:"age"`
	Profile       *struct {
		Name string `json:"name"`
	} `json:"profile"`
}

type genericJSONEnvelope struct {
	Results []genericJSONHit `json:"results"`
	Items   []genericJSONHit `json:"items"`
	Web     *struct {
		Results []genericJSONHit `json:"results"`
	} `json:"web"`
}

func parseGenericJSONSearchResponse(body []byte) ([]SearchHit, error) {
	var env genericJSONEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode search JSON response: %w", err)
	}
	var raw []genericJSONHit
	switch {
	case len(env.Results) > 0:
		raw = env.Results
	case env.Web != nil && len(env.Web.Results) > 0:
		raw = env.Web.Results
	case len(env.Items) > 0:
		raw = env.Items
	}

	hits := make([]SearchHit, 0, len(raw))
	for _, item := range raw {
		hitURL := cmp.Or(strings.TrimSpace(item.URL), strings.TrimSpace(item.Link))
		if hitURL == "" {
			continue
		}
		snippet := cmp.Or(
			strings.TrimSpace(item.Snippet),
			strings.TrimSpace(item.Content),
			strings.TrimSpace(item.Description),
		)
		source := strings.TrimSpace(item.Source)
		if source == "" && item.Profile != nil {
			source = strings.TrimSpace(item.Profile.Name)
		}
		if source == "" {
			source = strings.TrimSpace(item.Engine)
		}
		published := cmp.Or(
			strings.TrimSpace(item.PublishedAt),
			strings.TrimSpace(item.PublishedDate),
			strings.TrimSpace(item.PubDateCamel),
			strings.TrimSpace(item.PageAge),
			strings.TrimSpace(item.Age),
		)
		hits = append(hits, SearchHit{
			Title:       strings.TrimSpace(item.Title),
			URL:         hitURL,
			Snippet:     snippet,
			Source:      source,
			PublishedAt: published,
		})
	}
	return hits, nil
}

// --- Built-in Keyless DuckDuckGo HTML/Lite fallback provider ---

type duckDuckGoHTMLProvider struct {
	client  *Client
	baseURL string
}

func (p *duckDuckGoHTMLProvider) Name() string { return string(SearchProviderDuckDuckGo) }

func (p *duckDuckGoHTMLProvider) Search(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	u, err := url.Parse(p.baseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid duckduckgo base URL: %w", ErrInvalidURL, err)
	}
	q := u.Query()
	q.Set("q", applySiteOperators(req.Query, req.AllowedDomains))
	if df := recencyToDuckDuckGoDF(req.Recency); df != "" {
		q.Set("df", df)
	}
	u.RawQuery = q.Encode()

	resp, err := p.client.doSearchRequest(ctx, http.MethodGet, u.String(), nil, map[string]string{
		"Accept": "text/html,application/xhtml+xml;q=0.9,*/*;q=0.1",
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusAccepted {
		return nil, fmt.Errorf("%w: duckduckgo anti-bot challenge (%w)", ErrSearchUnavailable, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			URL:        resp.FinalURL,
		})
	}
	htmlText := decodeTextBytes(resp.Body, "")
	hits := parseDuckDuckGoHTML(htmlText)
	if len(hits) == 0 && looksLikeDuckDuckGoChallenge(htmlText) {
		return nil, fmt.Errorf("%w: duckduckgo anti-bot challenge detected at %s", ErrSearchUnavailable, resp.FinalURL)
	}
	return hits, nil
}

func looksLikeDuckDuckGoChallenge(rawHTML string) bool {
	lower := strings.ToLower(rawHTML)
	return strings.Contains(lower, "anomaly-modal") ||
		strings.Contains(lower, "challenge-form") ||
		strings.Contains(lower, "bots use duckduckgo too") ||
		strings.Contains(lower, "cc=botnet")
}

func recencyToDuckDuckGoDF(recency string) string {
	switch recency {
	case "day":
		return "d"
	case "week":
		return "w"
	case "month":
		return "m"
	case "year":
		return "y"
	default:
		return ""
	}
}

// parseDuckDuckGoHTML extracts SearchHits from DuckDuckGo HTML (result__a / result__snippet)
// and DuckDuckGo Lite (result-link / result-snippet) markup using our pure-stdlib HTML scanner.
func parseDuckDuckGoHTML(rawHTML string) []SearchHit {
	sc := newHTMLScanner(rawHTML)
	var (
		hits            []SearchHit
		lastHitAccepted bool
		inTitle         bool
		titleHref       string
		titleDepth      int
		titleBuf        strings.Builder
		inSnippet       bool
		snippetTag      string
		snippetDepth    int
		snippetBuf      strings.Builder
	)

	for {
		tok := sc.next()
		if tok.kind == htmlTokEOF {
			break
		}

		if inTitle {
			switch tok.kind {
			case htmlTokText:
				titleBuf.WriteString(tok.text)
			case htmlTokStartTag:
				if !tok.selfClosing && tok.tag == "a" {
					titleDepth++
				}
			case htmlTokEndTag:
				if tok.tag == "a" {
					titleDepth--
					if titleDepth <= 0 {
						inTitle = false
						if resolvedURL := unwrapDuckDuckGoURL(titleHref); resolvedURL != "" {
							hits = append(hits, SearchHit{
								Title: cleanSingleLineHTMLText(titleBuf.String()),
								URL:   resolvedURL,
							})
							lastHitAccepted = true
						} else {
							lastHitAccepted = false
						}
						titleBuf.Reset()
						titleHref = ""
					}
				}
			}
			continue
		}

		if inSnippet {
			switch tok.kind {
			case htmlTokText:
				snippetBuf.WriteString(tok.text)
			case htmlTokStartTag:
				if !tok.selfClosing && tok.tag == snippetTag {
					snippetDepth++
				}
			case htmlTokEndTag:
				if tok.tag == snippetTag {
					snippetDepth--
					if snippetDepth <= 0 {
						inSnippet = false
						if lastHitAccepted && len(hits) > 0 && hits[len(hits)-1].Snippet == "" {
							hits[len(hits)-1].Snippet = cleanSingleLineHTMLText(snippetBuf.String())
						}
						snippetBuf.Reset()
						snippetTag = ""
					}
				}
			}
			continue
		}

		if tok.kind != htmlTokStartTag {
			continue
		}
		if (tok.tag == "script" || tok.tag == "style") && !tok.selfClosing {
			sc.skipRawTextElement(tok.tag)
			continue
		}
		if tok.tag == "a" && !tok.selfClosing && (hasHTMLClass(tok.rawAttrs, "result__a") || hasHTMLClass(tok.rawAttrs, "result-link")) {
			inTitle = true
			titleDepth = 1
			titleHref = parseHTMLAttr(tok.rawAttrs, "href")
			titleBuf.Reset()
			continue
		}
		if !tok.selfClosing && (hasHTMLClass(tok.rawAttrs, "result__snippet") || hasHTMLClass(tok.rawAttrs, "result-snippet")) {
			inSnippet = true
			snippetTag = tok.tag
			snippetDepth = 1
			snippetBuf.Reset()
		}
	}
	return hits
}

func unwrapDuckDuckGoURL(rawHref string) string {
	href := strings.TrimSpace(rawHref)
	if href == "" {
		return ""
	}
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	if strings.HasPrefix(href, "/l/?") || strings.HasPrefix(href, "/l?") {
		href = "https://duckduckgo.com" + href
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasSuffix(host, "duckduckgo.com") {
		if target := strings.TrimSpace(u.Query().Get("uddg")); target != "" {
			if decoded, decErr := url.Parse(target); decErr == nil {
				scheme := strings.ToLower(decoded.Scheme)
				if (scheme == "http" || scheme == "https") && decoded.Hostname() != "" {
					return decoded.String()
				}
			}
			return ""
		}
		// Skip internal DuckDuckGo navigation/ad URLs (e.g. /y.js).
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return ""
	}
	return u.String()
}
