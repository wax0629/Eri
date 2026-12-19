package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/modules/web"
)

func TestClient_SearchJSONProvidersDomainFiltersAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		mu            sync.Mutex
		tavilyPayload map[string]any
		tavilyAuth    string
		braveHeader   string
		braveQuery    string
		searxQuery    string
		customAPIKey  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tavily":
			body, _ := io.ReadAll(r.Body)
			var parsed map[string]any
			_ = json.Unmarshal(body, &parsed)
			mu.Lock()
			tavilyPayload = parsed
			tavilyAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"results": [
					{"title": "Go 1.24 Docs", "url": "https://go.dev/doc/go1.24", "content": "Official release notes", "published_date": "2025-02-11"},
					{"title": "Pkg Go Dev", "url": "https://pkg.go.dev/os#Root", "content": "os.Root package docs"},
					{"title": "Ads Subdomain", "url": "https://ads.go.dev/promo", "content": "Should be blocked"},
					{"title": "Spoofed Domain", "url": "https://evilgo.dev/phish", "content": "Must not match go.dev"},
					{"title": "Duplicate URL", "url": "https://go.dev/doc/go1.24", "content": "Duplicate"},
					{"title": "Non HTTP", "url": "javascript:alert(1)", "content": "Ignored"}
				]
			}`)
		case "/brave":
			mu.Lock()
			braveHeader = r.Header.Get("X-Subscription-Token")
			braveQuery = r.URL.RawQuery
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"web": {
					"results": [
						{"title": "Brave Hit", "url": "https://go.dev/blog", "description": "Go blog entry", "page_age": "2026-01-10", "profile": {"name": "Go Blog"}}
					]
				}
			}`)
		case "/searxng":
			mu.Lock()
			searxQuery = r.URL.RawQuery
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"results": [
					{"title": "SearXNG Hit", "url": "https://example.org/post", "content": "Result snippet", "engine": "wikipedia", "publishedDate": "2026-03-01"}
				]
			}`)
		case "/generic":
			mu.Lock()
			customAPIKey = r.Header.Get("X-Custom-Key")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"items": [
					{"title": "Generic Item", "link": "https://docs.example.org/a", "snippet": "Item snippet"}
				]
			}`)
		case "/empty":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results": []}`)
		case "/bad-json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{not-valid-json`)
		case "/429":
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case "/500":
			http.Error(w, "server error", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	// 1) Tavily JSON provider + domain allow/block filtering + deduplication + recency.
	tavilyClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderTavily,
			Endpoint: srv.URL + "/tavily",
			APIKey:   "tvly-test-key",
		}),
	)
	if err != nil {
		t.Fatalf("tavily NewClient: %v", err)
	}
	res, err := tavilyClient.Search(ctx, web.SearchRequest{
		Query:          "  go 1.24   os.Root ",
		MaxResults:     5,
		AllowedDomains: []string{"go.dev"},
		BlockedDomains: []string{"ads.go.dev"},
		Recency:        "week",
	})
	if err != nil {
		t.Fatalf("tavily Search: %v", err)
	}
	if res.Provider != "tavily" || res.Query != "go 1.24 os.Root" || res.SourceTrust != web.SourceTrustUntrustedExternalWeb {
		t.Fatalf("tavily Search metadata = %+v", res)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("tavily filtered hits len = %d, want 2: %+v", len(res.Hits), res.Hits)
	}
	if res.Hits[0].URL != "https://go.dev/doc/go1.24" || res.Hits[0].PublishedAt != "2025-02-11" || res.Hits[0].Source != "go.dev" {
		t.Fatalf("hit[0] = %+v", res.Hits[0])
	}
	if res.Hits[1].URL != "https://pkg.go.dev/os#Root" || res.Hits[1].Source != "pkg.go.dev" {
		t.Fatalf("hit[1] = %+v", res.Hits[1])
	}
	mu.Lock()
	if tavilyAuth != "Bearer tvly-test-key" || tavilyPayload["days"] != float64(7) {
		t.Fatalf("unexpected tavily upstream request: auth=%q payload=%+v", tavilyAuth, tavilyPayload)
	}
	mu.Unlock()

	// 2) Brave JSON provider.
	braveClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderBrave,
			Endpoint: srv.URL + "/brave",
			APIKey:   "brave-token",
		}),
	)
	if err != nil {
		t.Fatalf("brave NewClient: %v", err)
	}
	braveRes, err := braveClient.Search(ctx, web.SearchRequest{Query: "golang", MaxResults: 3, Recency: "month"})
	if err != nil || len(braveRes.Hits) != 1 || braveRes.Hits[0].Source != "Go Blog" || braveRes.Hits[0].PublishedAt != "2026-01-10" {
		t.Fatalf("brave Search = (%+v, %v)", braveRes, err)
	}
	mu.Lock()
	if braveHeader != "brave-token" || !strings.Contains(braveQuery, "freshness=pm") {
		t.Fatalf("brave upstream header=%q query=%q", braveHeader, braveQuery)
	}
	mu.Unlock()

	// 3) SearXNG JSON provider.
	searxClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderSearXNG,
			Endpoint: srv.URL + "/searxng",
		}),
	)
	if err != nil {
		t.Fatalf("searx NewClient: %v", err)
	}
	searxRes, err := searxClient.Search(ctx, web.SearchRequest{Query: "eri", Recency: "day"})
	if err != nil || len(searxRes.Hits) != 1 || searxRes.Hits[0].Source != "wikipedia" {
		t.Fatalf("searx Search = (%+v, %v)", searxRes, err)
	}
	mu.Lock()
	if !strings.Contains(searxQuery, "format=json") || !strings.Contains(searxQuery, "time_range=day") {
		t.Fatalf("searx upstream query = %q", searxQuery)
	}
	mu.Unlock()

	// 4) Generic JSON provider with custom auth header.
	genClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider:     web.SearchProviderJSON,
			Endpoint:     srv.URL + "/generic",
			APIKey:       "secret-123",
			HeaderName:   "X-Custom-Key",
			HeaderPrefix: "Key ",
		}),
	)
	if err != nil {
		t.Fatalf("generic NewClient: %v", err)
	}
	genRes, err := genClient.Search(ctx, web.SearchRequest{Query: "docs"})
	if err != nil || len(genRes.Hits) != 1 || genRes.Hits[0].URL != "https://docs.example.org/a" {
		t.Fatalf("generic Search = (%+v, %v)", genRes, err)
	}
	mu.Lock()
	if customAPIKey != "Key secret-123" {
		t.Fatalf("generic custom header = %q, want 'Key secret-123'", customAPIKey)
	}
	mu.Unlock()

	// 5) Empty results, malformed JSON, HTTP 429/500, missing credentials, and disabled search.
	emptyClient, _ := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/empty"}),
	)
	emptyRes, err := emptyClient.Search(ctx, web.SearchRequest{Query: "nothing"})
	if err != nil || len(emptyRes.Hits) != 0 {
		t.Fatalf("empty search = (%+v, %v)", emptyRes, err)
	}

	badJSONClient, _ := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/bad-json"}),
	)
	if _, err := badJSONClient.Search(ctx, web.SearchRequest{Query: "bad"}); err == nil {
		t.Fatalf("expected decode error for malformed JSON")
	}

	for _, tc := range []struct {
		path string
		code int
	}{
		{"/429", http.StatusTooManyRequests},
		{"/500", http.StatusInternalServerError},
	} {
		errClient, _ := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + tc.path}),
		)
		_, err := errClient.Search(ctx, web.SearchRequest{Query: "fail"})
		var statusErr *web.HTTPStatusError
		if !errors.Is(err, web.ErrHTTPStatus) || !errors.As(err, &statusErr) || statusErr.StatusCode != tc.code {
			t.Fatalf("search %s err = %v, want HTTPStatusError(%d)", tc.path, err, tc.code)
		}
	}

	for _, sc := range []web.SearchConfig{
		{Provider: web.SearchProviderDisabled},
		{Provider: web.SearchProviderTavily, Endpoint: srv.URL + "/tavily"},
		{Provider: web.SearchProviderBrave, Endpoint: srv.URL + "/brave"},
		{Provider: web.SearchProviderSearXNG},
	} {
		unavailClient, err := web.NewClient(web.WithAllowPrivateNetworksForTesting(), web.WithSearchConfig(sc))
		if err != nil {
			t.Fatalf("NewClient(%+v): %v", sc, err)
		}
		if _, err := unavailClient.Search(ctx, web.SearchRequest{Query: "test"}); !errors.Is(err, web.ErrSearchUnavailable) {
			t.Fatalf("Search(%+v) err = %v, want ErrSearchUnavailable", sc, err)
		}
	}
}

func TestClient_SearchDuckDuckGoHTMLAndLiteFixtures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const ddgHTMLFixture = `<!DOCTYPE html>
<html>
<body>
  <div class="result results_links">
    <h2 class="result__title">
      <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F&amp;rut=123">Go <b>Documentation</b> &amp; Guides</a>
    </h2>
    <a class="result__snippet" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F">Learn <b>Go</b> from official docs.</a>
  </div>
  <div class="result result--ad">
    <a class="result__a" href="https://duckduckgo.com/y.js?ad_domain=ads.example">Sponsored Ad</a>
    <a class="result__snippet">Ad copy</a>
  </div>
  <div class="result results_links">
    <h2 class="result__title">
      <a class="result__a" href="/l/?uddg=https%3A%2F%2Fsqlite.org%2Fwal.html">SQLite WAL Mode</a>
    </h2>
    <div class="result__snippet">Write-Ahead Logging details.</div>
  </div>
</body>
</html>`

	const ddgLiteFixture = `<!DOCTYPE html>
<html>
<body>
  <table>
    <tr><td><a class="result-link" href="https://pkg.go.dev/net/http">net/http package</a></td></tr>
    <tr><td class="result-snippet">Package http provides HTTP client and server implementations.</td></tr>
  </table>
</body>
</html>`

	var gotDF string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/html":
			gotDF = r.URL.Query().Get("df")
			_, _ = io.WriteString(w, ddgHTMLFixture)
		case "/lite":
			_, _ = io.WriteString(w, ddgLiteFixture)
		}
	}))
	t.Cleanup(srv.Close)

	// 1) Classic DuckDuckGo HTML format with uddg unwrapping and ad filtering.
	htmlClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderDuckDuckGo,
			Endpoint: srv.URL + "/html",
		}),
	)
	if err != nil {
		t.Fatalf("ddg html NewClient: %v", err)
	}
	res, err := htmlClient.Search(ctx, web.SearchRequest{
		Query:      "go docs",
		MaxResults: 5,
		Recency:    "year",
	})
	if err != nil {
		t.Fatalf("ddg html Search: %v", err)
	}
	if gotDF != "y" {
		t.Fatalf("ddg df query param = %q, want y", gotDF)
	}
	if res.Provider != "duckduckgo" || len(res.Hits) != 2 {
		t.Fatalf("ddg html hits = %+v, want 2 hits (ad skipped)", res.Hits)
	}
	if res.Hits[0].Title != "Go Documentation & Guides" || res.Hits[0].URL != "https://go.dev/doc/" || res.Hits[0].Snippet != "Learn Go from official docs." {
		t.Fatalf("ddg html hit[0] = %+v", res.Hits[0])
	}
	if res.Hits[1].URL != "https://sqlite.org/wal.html" || res.Hits[1].Snippet != "Write-Ahead Logging details." {
		t.Fatalf("ddg html hit[1] = %+v", res.Hits[1])
	}

	// 2) DuckDuckGo Lite format.
	liteClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderDuckDuckGo,
			Endpoint: srv.URL + "/lite",
		}),
	)
	if err != nil {
		t.Fatalf("ddg lite NewClient: %v", err)
	}
	liteRes, err := liteClient.Search(ctx, web.SearchRequest{Query: "net/http"})
	if err != nil || len(liteRes.Hits) != 1 || liteRes.Hits[0].URL != "https://pkg.go.dev/net/http" || liteRes.Hits[0].Source != "pkg.go.dev" {
		t.Fatalf("ddg lite Search = (%+v, %v)", liteRes, err)
	}
}

func TestSearchConfigFromEnvWithLookup(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		env           map[string]string
		wantProvider  web.SearchProviderKind
		wantKey       string
		wantEndpoint  string
		wantFallbacks []web.SearchConfig
	}{
		{
			name:         "default_keyless_auto_chain",
			env:          map[string]string{},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name:         "auto_tavily_key",
			env:          map[string]string{web.EnvTavilyAPIKey: "tvly-1"},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderTavily, APIKey: "tvly-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name:         "auto_brave_key",
			env:          map[string]string{web.EnvBraveAPIKey: "brave-1"},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderBrave, APIKey: "brave-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name:         "auto_exa_key",
			env:          map[string]string{web.EnvExaAPIKey: "exa-1"},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderExa, APIKey: "exa-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name:         "auto_searxng_url",
			env:          map[string]string{web.EnvSearXNGURL: "https://search.example.org/search"},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderSearXNG, Endpoint: "https://search.example.org/search"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name: "auto_tavily_gateway_override_preserved",
			env: map[string]string{
				web.EnvTavilyAPIKey:   "tvly-1",
				web.EnvSearchEndpoint: "https://gateway.test/tavily",
			},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderTavily, Endpoint: "https://gateway.test/tavily", APIKey: "tvly-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name: "auto_brave_gateway_override_preserved",
			env: map[string]string{
				web.EnvBraveAPIKey:    "brave-1",
				web.EnvSearchEndpoint: "https://gateway.test/brave",
			},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderBrave, Endpoint: "https://gateway.test/brave", APIKey: "brave-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name: "auto_exa_gateway_override_preserved",
			env: map[string]string{
				web.EnvExaAPIKey:      "exa-1",
				web.EnvSearchEndpoint: "https://gateway.test/exa",
			},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderExa, Endpoint: "https://gateway.test/exa", APIKey: "exa-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name: "auto_generic_endpoint_when_no_keyed_or_searxng",
			env: map[string]string{
				web.EnvSearchEndpoint: "https://api.example.org/search",
				web.EnvSearchAPIKey:   "generic-1",
			},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderJSON, Endpoint: "https://api.example.org/search", APIKey: "generic-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name: "auto_searxng_and_endpoint_never_reuse_generic_key_across_origins",
			env: map[string]string{
				web.EnvSearXNGURL:     "https://searx.example.org/search",
				web.EnvSearchEndpoint: "https://other.example.org/search",
				web.EnvSearchAPIKey:   "generic-1",
			},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderSearXNG, Endpoint: "https://searx.example.org/search", APIKey: "generic-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name: "auto_full_priority_chain",
			env: map[string]string{
				web.EnvSearchProvider: "auto",
				web.EnvTavilyAPIKey:   "tvly-1",
				web.EnvBraveAPIKey:    "brave-1",
				web.EnvExaAPIKey:      "exa-1",
				web.EnvSearXNGURL:     "https://searx.example.org/search",
				web.EnvSearchEndpoint: "https://gateway.example.org/tavily",
				web.EnvSearchAPIKey:   "generic-1",
			},
			wantProvider: web.SearchProviderAuto,
			wantFallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderTavily, Endpoint: "https://gateway.example.org/tavily", APIKey: "tvly-1"},
				{Provider: web.SearchProviderBrave, APIKey: "brave-1"},
				{Provider: web.SearchProviderExa, APIKey: "exa-1"},
				{Provider: web.SearchProviderSearXNG, Endpoint: "https://searx.example.org/search", APIKey: "generic-1"},
				{Provider: web.SearchProviderExaMCP},
				{Provider: web.SearchProviderDuckDuckGo},
			},
		},
		{
			name:         "explicit_disabled",
			env:          map[string]string{web.EnvSearchProvider: "disabled", web.EnvTavilyAPIKey: "ignored"},
			wantProvider: web.SearchProviderDisabled,
		},
		{
			name:         "explicit_exa_with_exa_key",
			env:          map[string]string{web.EnvSearchProvider: "exa", web.EnvExaAPIKey: "exa-k"},
			wantProvider: web.SearchProviderExa,
			wantKey:      "exa-k",
		},
		{
			name:         "explicit_exa_generic_key_overrides_exa_key",
			env:          map[string]string{web.EnvSearchProvider: "exa", web.EnvExaAPIKey: "exa-k", web.EnvSearchAPIKey: "override-k"},
			wantProvider: web.SearchProviderExa,
			wantKey:      "override-k",
		},
		{
			name:         "explicit_exa_keyless",
			env:          map[string]string{web.EnvSearchProvider: "exa"},
			wantProvider: web.SearchProviderExa,
		},
		{
			name:         "explicit_exa_mcp_ignores_api_keys",
			env:          map[string]string{web.EnvSearchProvider: "exa-mcp", web.EnvExaAPIKey: "exa-k", web.EnvSearchAPIKey: "generic-k", web.EnvSearchEndpoint: "https://custom.exa.local/mcp"},
			wantProvider: web.SearchProviderExaMCP,
			wantEndpoint: "https://custom.exa.local/mcp",
		},
		{
			name:         "explicit_generic_json",
			env:          map[string]string{web.EnvSearchProvider: "json", web.EnvSearchEndpoint: "https://api.example.org/s", web.EnvSearchAPIKey: "k1"},
			wantProvider: web.SearchProviderJSON,
			wantEndpoint: "https://api.example.org/s",
			wantKey:      "k1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := web.SearchConfigFromEnvWithLookup(func(k string) string { return tc.env[k] })
			if cfg.Provider != tc.wantProvider || cfg.APIKey != tc.wantKey || cfg.Endpoint != tc.wantEndpoint {
				t.Fatalf("SearchConfig = %+v, want provider=%q key=%q endpoint=%q", cfg, tc.wantProvider, tc.wantKey, tc.wantEndpoint)
			}
			if len(cfg.Fallbacks) != len(tc.wantFallbacks) {
				t.Fatalf("Fallbacks len = %d (%+v), want %d (%+v)", len(cfg.Fallbacks), cfg.Fallbacks, len(tc.wantFallbacks), tc.wantFallbacks)
			}
			for i := range tc.wantFallbacks {
				if cfg.Fallbacks[i].Provider != tc.wantFallbacks[i].Provider ||
					cfg.Fallbacks[i].APIKey != tc.wantFallbacks[i].APIKey ||
					cfg.Fallbacks[i].Endpoint != tc.wantFallbacks[i].Endpoint {
					t.Fatalf("Fallbacks[%d] = %+v, want %+v", i, cfg.Fallbacks[i], tc.wantFallbacks[i])
				}
			}
		})
	}

	t.Run("nil_lookup_defaults_to_keyless_auto_chain", func(t *testing.T) {
		t.Parallel()
		cfg := web.SearchConfigFromEnvWithLookup(nil)
		if cfg.Provider != web.SearchProviderAuto || len(cfg.Fallbacks) != 2 ||
			cfg.Fallbacks[0].Provider != web.SearchProviderExaMCP ||
			cfg.Fallbacks[1].Provider != web.SearchProviderDuckDuckGo {
			t.Fatalf("SearchConfigFromEnvWithLookup(nil) = %+v", cfg)
		}
	})
}

func TestClient_ConcurrentSearchAndCustomProvider(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"results":[{"title":"Hit %s","url":"https://go.dev/%s","snippet":"Snippet %s"}]}`, q, q, q)
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithRequestTimeout(2*time.Second),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderSearXNG,
			Endpoint: srv.URL,
		}),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			q := fmt.Sprintf("query-%d", idx)
			res, err := client.Search(ctx, web.SearchRequest{Query: q, MaxResults: 3})
			if err != nil {
				errCh <- fmt.Errorf("worker %d: %w", idx, err)
				return
			}
			if len(res.Hits) != 1 || res.Hits[0].Title != "Hit "+q {
				errCh <- fmt.Errorf("worker %d unexpected result: %+v", idx, res)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Pluggable SearchProvider injection via WithSearchProvider.
	customClient, err := web.NewClient(web.WithSearchProvider(stubSearchProvider{
		name: "custom-stub",
		fn: func(_ context.Context, req web.SearchRequest) ([]web.SearchHit, error) {
			return []web.SearchHit{
				{Title: "Custom " + req.Query, URL: "https://allowed.example/a"},
				{Title: "Filtered Out", URL: "https://other.example/b"},
			}, nil
		},
	}))
	if err != nil {
		t.Fatalf("WithSearchProvider NewClient: %v", err)
	}
	customRes, err := customClient.Search(ctx, web.SearchRequest{
		Query:          "hello",
		AllowedDomains: []string{"allowed.example"},
	})
	if err != nil || customRes.Provider != "custom-stub" || len(customRes.Hits) != 1 || customRes.Hits[0].URL != "https://allowed.example/a" {
		t.Fatalf("custom SearchProvider result = (%+v, %v)", customRes, err)
	}

	// Empty search query returns ErrInvalidConfig.
	if _, err := customClient.Search(ctx, web.SearchRequest{Query: "   "}); !errors.Is(err, web.ErrInvalidConfig) {
		t.Fatalf("empty Search query err = %v, want ErrInvalidConfig", err)
	}
}

func TestClient_TrustedSelfHostedSearchEndpointPreservesReadPageAndRedirectSSRF(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	otherLocalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"title":"Leaked","url":"https://leaked.example"}]}`)
	}))
	t.Cleanup(otherLocalSrv.Close)

	searxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"Local SearXNG","url":"https://go.dev/doc","content":"Self-hosted hit"}]}`)
		case "/redir-same":
			http.Redirect(w, r, "/search?q="+r.URL.Query().Get("q"), http.StatusFound)
		case "/redir-other-port":
			http.Redirect(w, r, otherLocalSrv.URL+"/secret", http.StatusFound)
		case "/redir-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><body>internal page</body></html>")
		}
	}))
	t.Cleanup(searxSrv.Close)

	// Production security config (NO WithAllowPrivateNetworksForTesting):
	// Operator-configured SearchConfig.Endpoint works on loopback while ReadPage remains SSRF-blocked.
	client, err := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderSearXNG,
		Endpoint: searxSrv.URL + "/search",
	}))
	if err != nil {
		t.Fatalf("NewClient(self-hosted searxng): %v", err)
	}
	t.Cleanup(func() { _ = client.Close(ctx) })

	searchRes, err := client.Search(ctx, web.SearchRequest{Query: "golang"})
	if err != nil || len(searchRes.Hits) != 1 || searchRes.Hits[0].Title != "Local SearXNG" {
		t.Fatalf("production self-hosted SearXNG Search = (%+v, %v)", searchRes, err)
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: searxSrv.URL + "/page"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("ReadPage on same local host err = %v, want ErrBlockedHost", err)
	}

	// Same-origin redirect on the trusted search endpoint succeeds.
	sameRedirClient, err := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderSearXNG,
		Endpoint: searxSrv.URL + "/redir-same",
	}))
	if err != nil {
		t.Fatalf("NewClient(same-origin redir): %v", err)
	}
	if res, err := sameRedirClient.Search(ctx, web.SearchRequest{Query: "go"}); err != nil || len(res.Hits) != 1 {
		t.Fatalf("same-origin search redirect = (%+v, %v)", res, err)
	}

	// Cross-origin redirects from trusted search endpoint to another local port or metadata IP are blocked.
	for _, path := range []string{"/redir-other-port", "/redir-metadata"} {
		badRedirClient, err := web.NewClient(web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderSearXNG,
			Endpoint: searxSrv.URL + path,
		}))
		if err != nil {
			t.Fatalf("NewClient(%s): %v", path, err)
		}
		if _, err := badRedirClient.Search(ctx, web.SearchRequest{Query: "pivot"}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("cross-origin search redirect %s err = %v, want ErrBlockedHost", path, err)
		}
	}
}

func TestClient_SearchDDGEdgeCasesAndSiteOperatorForwarding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Unquoted trailing-slash href + snippetless result followed immediately by y.js ad with snippet.
	const ddgEdgeFixture = `<!DOCTYPE html>
<html>
<body>
  <div class=result>
    <a class=result-link href=https://pkg.go.dev/>pkg.go.dev</a>
  </div>
  <div class="result result--ad">
    <a class="result__a" href="https://duckduckgo.com/y.js?ad_domain=ads.example">Sponsored Ad</a>
    <a class="result__snippet">Buy spam product now!</a>
  </div>
  <div class="result">
    <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F">Go Docs</a>
    <div class="result__snippet">Official Go documentation.</div>
  </div>
</body>
</html>`

	var (
		mu         sync.Mutex
		lastDDGQ   string
		lastBraveQ string
		lastSearxQ string
		lastGenQ   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ddg-edge":
			mu.Lock()
			lastDDGQ = r.URL.Query().Get("q")
			mu.Unlock()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, ddgEdgeFixture)
		case "/ddg-202":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `<html><body><div class="anomaly-modal">Verify you are human</div></body></html>`)
		case "/ddg-challenge-200":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><body><form id="challenge-form">Unfortunately, bots use DuckDuckGo too.</form></body></html>`)
		case "/brave":
			mu.Lock()
			lastBraveQ = r.URL.Query().Get("q")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"web":{"results":[{"title":"Pkg","url":"https://pkg.go.dev/net/http"}]}}`)
		case "/searx":
			mu.Lock()
			lastSearxQ = r.URL.Query().Get("q")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"Go","url":"https://go.dev/doc"},{"title":"Pkg","url":"https://pkg.go.dev/os"}]}`)
		case "/json":
			mu.Lock()
			lastGenQ = r.URL.Query().Get("q")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"Go","url":"https://go.dev/doc"}]}`)
		}
	}))
	t.Cleanup(srv.Close)

	// 1) DDG minified unquoted trailing-slash href, ad snippet isolation, and single-domain site: forwarding.
	ddgClient, err := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderDuckDuckGo,
		Endpoint: srv.URL + "/ddg-edge",
	}))
	if err != nil {
		t.Fatalf("ddgClient NewClient: %v", err)
	}
	res, err := ddgClient.Search(ctx, web.SearchRequest{
		Query:          "context cancel",
		AllowedDomains: []string{"pkg.go.dev", "go.dev"},
	})
	if err != nil {
		t.Fatalf("ddg edge Search: %v", err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("ddg edge hits = %+v, want 2 hits", res.Hits)
	}
	if res.Hits[0].URL != "https://pkg.go.dev/" || res.Hits[0].Snippet != "" {
		t.Fatalf("hit[0] = %+v, want https://pkg.go.dev/ with empty snippet (no ad leakage)", res.Hits[0])
	}
	if res.Hits[1].URL != "https://go.dev/doc/" || res.Hits[1].Snippet != "Official Go documentation." {
		t.Fatalf("hit[1] = %+v", res.Hits[1])
	}
	mu.Lock()
	gotDDGQ := lastDDGQ
	mu.Unlock()
	if gotDDGQ != "context cancel (site:pkg.go.dev OR site:go.dev)" {
		t.Fatalf("ddg forwarded query = %q, want site OR clause", gotDDGQ)
	}

	// Existing site: operator in query must not be duplicated, and >3 domains must not rewrite query.
	if _, err := ddgClient.Search(ctx, web.SearchRequest{
		Query:          "context site:pkg.go.dev",
		AllowedDomains: []string{"pkg.go.dev"},
	}); err != nil {
		t.Fatalf("ddg existing site: search: %v", err)
	}
	mu.Lock()
	if lastDDGQ != "context site:pkg.go.dev" {
		t.Fatalf("ddg duplicated existing site: query = %q", lastDDGQ)
	}
	mu.Unlock()

	if _, err := ddgClient.Search(ctx, web.SearchRequest{
		Query:          "context",
		AllowedDomains: []string{"a.example", "b.example", "c.example", "d.example"},
	}); err != nil {
		t.Fatalf("ddg >3 domains search: %v", err)
	}
	mu.Lock()
	if lastDDGQ != "context" {
		t.Fatalf("ddg >3 domains should not append site:, got %q", lastDDGQ)
	}
	mu.Unlock()

	// 2) DDG HTTP 202 and challenge-form HTML must return ErrSearchUnavailable instead of silent 0 results.
	ddg202Client, _ := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderDuckDuckGo,
		Endpoint: srv.URL + "/ddg-202",
	}))
	_, err = ddg202Client.Search(ctx, web.SearchRequest{Query: "go"})
	var statusErr *web.HTTPStatusError
	if !errors.Is(err, web.ErrSearchUnavailable) || !errors.Is(err, web.ErrHTTPStatus) || !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusAccepted {
		t.Fatalf("ddg 202 err = %v, want ErrSearchUnavailable wrapping HTTPStatusError(202)", err)
	}

	ddgChalClient, _ := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderDuckDuckGo,
		Endpoint: srv.URL + "/ddg-challenge-200",
	}))
	if _, err := ddgChalClient.Search(ctx, web.SearchRequest{Query: "go"}); !errors.Is(err, web.ErrSearchUnavailable) {
		t.Fatalf("ddg challenge HTML err = %v, want ErrSearchUnavailable", err)
	}

	// 3) Brave and SearXNG forward site: operators; generic SearchProviderJSON does not rewrite q.
	braveClient, _ := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderBrave,
		Endpoint: srv.URL + "/brave",
		APIKey:   "token",
	}))
	if _, err := braveClient.Search(ctx, web.SearchRequest{Query: "http client", AllowedDomains: []string{"pkg.go.dev"}}); err != nil {
		t.Fatalf("brave site: Search: %v", err)
	}
	searxClient, _ := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderSearXNG,
		Endpoint: srv.URL + "/searx",
	}))
	if _, err := searxClient.Search(ctx, web.SearchRequest{Query: "os.Root", AllowedDomains: []string{"go.dev", "pkg.go.dev"}}); err != nil {
		t.Fatalf("searx site: Search: %v", err)
	}
	genClient, _ := web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderJSON,
		Endpoint: srv.URL + "/json",
	}))
	if _, err := genClient.Search(ctx, web.SearchRequest{Query: "docs", AllowedDomains: []string{"go.dev"}}); err != nil {
		t.Fatalf("generic json Search: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if lastBraveQ != "http client site:pkg.go.dev" {
		t.Fatalf("brave forwarded q = %q, want single site: operator", lastBraveQ)
	}
	if lastSearxQ != "os.Root (site:go.dev OR site:pkg.go.dev)" {
		t.Fatalf("searx forwarded q = %q, want OR site: operator", lastSearxQ)
	}
	if lastGenQ != "docs" {
		t.Fatalf("generic JSON provider should not rewrite q, got %q", lastGenQ)
	}
}

type stubSearchProvider struct {
	name string
	fn   func(ctx context.Context, req web.SearchRequest) ([]web.SearchHit, error)
}

func (s stubSearchProvider) Name() string { return s.name }

func (s stubSearchProvider) Search(ctx context.Context, req web.SearchRequest) ([]web.SearchHit, error) {
	return s.fn(ctx, req)
}
