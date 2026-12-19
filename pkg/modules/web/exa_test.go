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
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/modules/web"
)

func TestClient_SearchExaKeylessMCP_JSONAndSSE(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const exaMCPTextPayload = `Title: Go 1.24 Release Notes - The Go Programming Language
URL: https://go.dev/doc/go1.24
Published: N/A
Author: N/A
Highlights:
## Introduction to Go 1.24
Go 1.24 introduces generic type aliases and os.Root.
---
Section after embedded horizontal rule stays in first hit.
---

Title: Go 1.24 is released!
URL: https://go.dev/blog/go1.24
Published: 2025-02-11T00:00:00.000Z
Author: Junyang Shao
Highlights:
Official announcement of Go 1.24 release.
---

Title: Blocked Ad Subdomain
URL: https://ads.go.dev/promo
Published: 2025-02-12
Highlights:
Must be excluded by BlockedDomains.
---

Title: External Domain
URL: https://other.example/post
Published: 2025-02-13
Highlights:
Must be excluded by AllowedDomains.`

	const exaMCPCompactText = `Title: Compact First
Published Date: 2026-01-15
URL: https://pkg.go.dev/os
Text: Package os provides platform-independent OS interfaces.

URL: https://pkg.go.dev/net/http
Title: Compact Second
Summary: Package http provides HTTP client and server implementations.`

	var (
		mu              sync.Mutex
		gotMethod       string
		gotToolName     string
		gotQuery        string
		gotObjective    string
		gotNumResults   float64
		gotAccept       string
		gotAPIKeyHeader string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rpcReq struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &rpcReq)
		mu.Lock()
		gotMethod = rpcReq.Method
		gotToolName = rpcReq.Params.Name
		if q, ok := rpcReq.Params.Arguments["query"].(string); ok {
			gotQuery = q
		}
		if obj, ok := rpcReq.Params.Arguments["objective"].(string); ok {
			gotObjective = obj
		}
		if n, ok := rpcReq.Params.Arguments["numResults"].(float64); ok {
			gotNumResults = n
		}
		gotAccept = r.Header.Get("Accept")
		gotAPIKeyHeader = r.Header.Get("X-Api-Key")
		mu.Unlock()

		switch r.URL.Path {
		case "/mcp-sse":
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": exaMCPTextPayload},
					},
				},
			})
			_, _ = io.WriteString(w, ": keepalive comment\r\n")
			_, _ = io.WriteString(w, "event: notification\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\r\n\r\n")
			_, _ = io.WriteString(w, "event: message\r\ndata: "+string(payload)+"\r\n\r\n")
		case "/mcp-json":
			w.Header().Set("Content-Type", "application/json")
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": exaMCPCompactText},
					},
				},
			})
			_, _ = w.Write(payload)
		case "/mcp-json-content":
			w.Header().Set("Content-Type", "application/json")
			inner := `{"results":[{"title":"JSON Hit","url":"https://go.dev/ref/spec","highlights":["Spec excerpt one.","Spec excerpt two."],"publishedDate":"2026-02-01"}]}`
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": inner},
					},
				},
			})
			_, _ = w.Write(payload)
		case "/mcp-json-array-content":
			w.Header().Set("Content-Type", "application/json")
			inner := `[{"title":"Array Hit","url":"https://go.dev/doc/effective_go","summary":"Effective Go tips"}]`
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": inner},
					},
				},
			})
			_, _ = w.Write(payload)
		case "/mcp-long-snippet":
			w.Header().Set("Content-Type", "application/json")
			longBody := "Title: Long Doc\nURL: https://go.dev/long\nHighlights:\n" + strings.Repeat("word ", 260)
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": longBody},
					},
				},
			})
			_, _ = w.Write(payload)
		}
	}))
	t.Cleanup(srv.Close)

	// 1) SSE response with real Exa MCP text structure, embedded "---", N/A cleanup, and domain filters.
	sseClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExa,
			Endpoint: srv.URL + "/mcp-sse",
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(exa mcp sse): %v", err)
	}
	res, err := sseClient.Search(ctx, web.SearchRequest{
		Query:          "golang 1.24 release notes",
		MaxResults:     3,
		AllowedDomains: []string{"go.dev"},
		BlockedDomains: []string{"ads.go.dev"},
		Recency:        "year",
	})
	if err != nil {
		t.Fatalf("exa mcp sse Search: %v", err)
	}
	if res.Provider != "exa-mcp" || res.SourceTrust != web.SourceTrustUntrustedExternalWeb {
		t.Fatalf("exa mcp sse metadata = %+v", res)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("exa mcp sse hits len = %d, want 2: %+v", len(res.Hits), res.Hits)
	}
	if res.Hits[0].Title != "Go 1.24 Release Notes - The Go Programming Language" ||
		res.Hits[0].URL != "https://go.dev/doc/go1.24" ||
		res.Hits[0].PublishedAt != "" ||
		res.Hits[0].Source != "go.dev" ||
		!strings.Contains(res.Hits[0].Snippet, "embedded horizontal rule stays in first hit") {
		t.Fatalf("hit[0] = %+v", res.Hits[0])
	}
	if res.Hits[1].URL != "https://go.dev/blog/go1.24" ||
		res.Hits[1].PublishedAt != "2025-02-11T00:00:00.000Z" ||
		res.Hits[1].Source != "go.dev" {
		t.Fatalf("hit[1] = %+v", res.Hits[1])
	}
	mu.Lock()
	if gotMethod != "tools/call" || gotToolName != "web_search_exa" || gotQuery != "golang 1.24 release notes site:go.dev" {
		t.Fatalf("unexpected exa mcp rpc request: method=%q tool=%q query=%q", gotMethod, gotToolName, gotQuery)
	}
	if !strings.Contains(gotObjective, "go.dev") || !strings.Contains(gotObjective, "ads.go.dev") || !strings.Contains(gotObjective, "year") {
		t.Fatalf("unexpected exa mcp objective = %q", gotObjective)
	}
	if gotNumResults != 9 || !strings.Contains(gotAccept, "text/event-stream") || gotAPIKeyHeader != "" {
		t.Fatalf("unexpected exa mcp headers/args: numResults=%v accept=%q x-api-key=%q", gotNumResults, gotAccept, gotAPIKeyHeader)
	}
	mu.Unlock()

	// 2) Direct JSON-RPC response + explicit SearchProviderExaMCP must not send x-api-key even if APIKey field is populated.
	jsonClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExaMCP,
			Endpoint: srv.URL + "/mcp-json",
			APIKey:   "must-not-be-sent",
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(exa mcp json): %v", err)
	}
	jsonRes, err := jsonClient.Search(ctx, web.SearchRequest{Query: "go stdlib"})
	if err != nil {
		t.Fatalf("exa mcp json Search: %v", err)
	}
	if jsonRes.Provider != "exa-mcp" || len(jsonRes.Hits) != 2 {
		t.Fatalf("exa mcp json res = %+v", jsonRes)
	}
	if jsonRes.Hits[0].URL != "https://pkg.go.dev/os" || jsonRes.Hits[0].PublishedAt != "2026-01-15" ||
		!strings.Contains(jsonRes.Hits[0].Snippet, "platform-independent OS interfaces") {
		t.Fatalf("json hit[0] = %+v", jsonRes.Hits[0])
	}
	if jsonRes.Hits[1].Title != "Compact Second" || jsonRes.Hits[1].URL != "https://pkg.go.dev/net/http" ||
		!strings.Contains(jsonRes.Hits[1].Snippet, "HTTP client and server") {
		t.Fatalf("json hit[1] = %+v", jsonRes.Hits[1])
	}
	mu.Lock()
	if gotAPIKeyHeader != "" {
		t.Fatalf("SearchProviderExaMCP must not send x-api-key, got %q", gotAPIKeyHeader)
	}
	mu.Unlock()

	// 3) JSON object and JSON array embedded inside MCP content[].text.
	for _, tc := range []struct {
		path    string
		wantURL string
		wantSn  string
	}{
		{"/mcp-json-content", "https://go.dev/ref/spec", "Spec excerpt one. ... Spec excerpt two."},
		{"/mcp-json-array-content", "https://go.dev/doc/effective_go", "Effective Go tips"},
	} {
		c, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderExaMCP,
				Endpoint: srv.URL + tc.path,
			}),
		)
		if err != nil {
			t.Fatalf("NewClient(%s): %v", tc.path, err)
		}
		r, err := c.Search(ctx, web.SearchRequest{Query: "go"})
		if err != nil || len(r.Hits) != 1 || r.Hits[0].URL != tc.wantURL || r.Hits[0].Snippet != tc.wantSn {
			t.Fatalf("Search(%s) = (%+v, %v)", tc.path, r, err)
		}
	}

	// 4) Very long highlights are bounded cleanly with "..." suffix.
	longClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExaMCP,
			Endpoint: srv.URL + "/mcp-long-snippet",
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(long snippet): %v", err)
	}
	longRes, err := longClient.Search(ctx, web.SearchRequest{Query: "long"})
	if err != nil || len(longRes.Hits) != 1 {
		t.Fatalf("long snippet Search = (%+v, %v)", longRes, err)
	}
	if !strings.HasSuffix(longRes.Hits[0].Snippet, "...") || len([]rune(longRes.Hits[0].Snippet)) > 600 {
		t.Fatalf("long snippet len=%d suffix=%q", len([]rune(longRes.Hits[0].Snippet)), longRes.Hits[0].Snippet[max(0, len(longRes.Hits[0].Snippet)-10):])
	}
}

func TestClient_SearchExaAPIKeyMode_FiltersRecencyAndCredentialSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const secretKey = "exa-super-secret-token-98765"

	var (
		mu               sync.Mutex
		gotPayload       map[string]any
		gotAPIKey        string
		redirectedAPIKey string
	)

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		redirectedAPIKey = r.Header.Get("X-Api-Key")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"title":"Redirected","url":"https://go.dev/doc","summary":"ok"}]}`)
	}))
	t.Cleanup(targetSrv.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			body, _ := io.ReadAll(r.Body)
			var parsed map[string]any
			_ = json.Unmarshal(body, &parsed)
			mu.Lock()
			gotPayload = parsed
			gotAPIKey = r.Header.Get("X-Api-Key")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"results": [
					{
						"title": "Exa API Hit 1",
						"url": "https://go.dev/doc/go1.24",
						"publishedDate": "2025-02-11T00:00:00.000Z",
						"highlights": ["Highlight A", "Highlight B"]
					},
					{
						"title": "Exa API Hit 2",
						"url": "https://pkg.go.dev/context",
						"summary": "Context summary"
					},
					{
						"title": "Blocked Subdomain",
						"url": "https://ads.go.dev/banner",
						"text": "Should be filtered out"
					}
				]
			}`)
		case "/redirect-cross-origin":
			http.Redirect(w, r, targetSrv.URL+"/dest", http.StatusFound)
		case "/429":
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case "/401":
			http.Error(w, "invalid api key", http.StatusUnauthorized)
		case "/202":
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "accepted challenge")
		case "/bad-json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{invalid")
		}
	}))
	t.Cleanup(srv.Close)

	fixedNow := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithClock(func() time.Time { return fixedNow }),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExa,
			Endpoint: srv.URL + "/search",
			APIKey:   secretKey,
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(exa api): %v", err)
	}

	res, err := client.Search(ctx, web.SearchRequest{
		Query:          "go 1.24 context",
		MaxResults:     5,
		AllowedDomains: []string{"go.dev"},
		BlockedDomains: []string{"ads.go.dev"},
		Recency:        "week",
	})
	if err != nil {
		t.Fatalf("exa api Search: %v", err)
	}
	if res.Provider != "exa" || res.SourceTrust != web.SourceTrustUntrustedExternalWeb {
		t.Fatalf("exa api metadata = %+v", res)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("exa api hits len = %d, want 2: %+v", len(res.Hits), res.Hits)
	}
	if res.Hits[0].Snippet != "Highlight A ... Highlight B" || res.Hits[0].PublishedAt != "2025-02-11T00:00:00.000Z" {
		t.Fatalf("exa api hit[0] = %+v", res.Hits[0])
	}
	if res.Hits[1].Snippet != "Context summary" || res.Hits[1].Source != "pkg.go.dev" {
		t.Fatalf("exa api hit[1] = %+v", res.Hits[1])
	}

	mu.Lock()
	if gotAPIKey != secretKey {
		t.Fatalf("exa api x-api-key = %q, want configured key", gotAPIKey)
	}
	if gotPayload["query"] != "go 1.24 context" || gotPayload["numResults"] != float64(15) {
		t.Fatalf("exa api payload query/numResults = %+v", gotPayload)
	}
	if gotPayload["startPublishedDate"] != "2026-03-08T12:00:00Z" {
		t.Fatalf("exa api startPublishedDate = %v, want 2026-03-08T12:00:00Z", gotPayload["startPublishedDate"])
	}
	mu.Unlock()

	// Cross-origin redirect must strip x-api-key header.
	redirClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExa,
			Endpoint: srv.URL + "/redirect-cross-origin",
			APIKey:   secretKey,
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(exa redirect): %v", err)
	}
	if _, err := redirClient.Search(ctx, web.SearchRequest{Query: "redir"}); err != nil {
		t.Fatalf("exa redirect Search: %v", err)
	}
	mu.Lock()
	if redirectedAPIKey != "" {
		t.Fatalf("cross-origin redirect leaked x-api-key: %q", redirectedAPIKey)
	}
	mu.Unlock()

	// Error paths must map statuses properly and never leak the API key.
	for _, tc := range []struct {
		path    string
		wantErr error
		status  int
	}{
		{"/429", web.ErrHTTPStatus, http.StatusTooManyRequests},
		{"/401", web.ErrHTTPStatus, http.StatusUnauthorized},
		{"/202", web.ErrSearchUnavailable, http.StatusAccepted},
		{"/bad-json", nil, 0},
	} {
		errClient, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderExa,
				Endpoint: srv.URL + tc.path,
				APIKey:   secretKey,
			}),
		)
		if err != nil {
			t.Fatalf("NewClient(%s): %v", tc.path, err)
		}
		_, err = errClient.Search(ctx, web.SearchRequest{Query: "fail"})
		if err == nil {
			t.Fatalf("Search(%s) expected error, got nil", tc.path)
		}
		if strings.Contains(err.Error(), secretKey) {
			t.Fatalf("Search(%s) leaked secret key in error: %v", tc.path, err)
		}
		if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Fatalf("Search(%s) err = %v, want %v", tc.path, err, tc.wantErr)
		}
		if tc.status > 0 {
			var statusErr *web.HTTPStatusError
			if !errors.As(err, &statusErr) || statusErr.StatusCode != tc.status {
				t.Fatalf("Search(%s) statusErr = %+v, want %d", tc.path, statusErr, tc.status)
			}
		}
	}

	// Control characters in API key must fail NewClient without leaking the secret.
	_, err = web.NewClient(web.WithSearchConfig(web.SearchConfig{
		Provider: web.SearchProviderExa,
		APIKey:   secretKey + "\r\nX-Injected: 1",
	}))
	if !errors.Is(err, web.ErrInvalidConfig) {
		t.Fatalf("control-char API key err = %v, want ErrInvalidConfig", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("control-char API key error leaked secret: %v", err)
	}
}

func TestClient_SearchExaMCPErrorsAndLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/429":
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case "/202":
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "challenge")
		case "/rpc-error":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"rate limit exceeded"}}`)
		case "/tool-error":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"isError\":true,\"content\":[{\"type\":\"text\",\"text\":\"upstream quota exceeded\"}]}}\n\n")
		case "/empty":
			w.WriteHeader(http.StatusOK)
		case "/sse-no-data":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": comment only\n\n")
		case "/sse-bad-json":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {broken\n\n")
		case "/missing-result":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1}`)
		case "/too-large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, strings.Repeat("X", 2048))
		}
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		path    string
		wantErr error
	}{
		{"/429", web.ErrHTTPStatus},
		{"/202", web.ErrSearchUnavailable},
		{"/rpc-error", web.ErrSearchUnavailable},
		{"/tool-error", web.ErrSearchUnavailable},
		{"/empty", web.ErrSearchUnavailable},
		{"/sse-no-data", web.ErrSearchUnavailable},
		{"/missing-result", web.ErrSearchUnavailable},
		{"/too-large", web.ErrBodyTooLarge},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			c, err := web.NewClient(
				web.WithAllowPrivateNetworksForTesting(),
				web.WithMaxBodyBytes(512),
				web.WithSearchConfig(web.SearchConfig{
					Provider: web.SearchProviderExaMCP,
					Endpoint: srv.URL + tc.path,
				}),
			)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			_, err = c.Search(ctx, web.SearchRequest{Query: "test"})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Search(%s) err = %v, want %v", tc.path, err, tc.wantErr)
			}
		})
	}

	c, _ := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExaMCP,
			Endpoint: srv.URL + "/sse-bad-json",
		}),
	)
	if _, err := c.Search(ctx, web.SearchRequest{Query: "test"}); err == nil {
		t.Fatalf("expected error for malformed SSE JSON payload")
	}
}

func TestClient_SearchAutoFallbackChain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const ddgOKHTML = `<!DOCTYPE html><html><body>
		<div class="result"><a class="result__a" href="https://go.dev/doc/ddg">DDG Fallback Hit</a>
		<div class="result__snippet">Served by DuckDuckGo fallback.</div></div>
	</body></html>`

	const exaOKSSE = "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"Title: Exa MCP Hit\\nURL: https://go.dev/doc/exa\\nHighlights:\\nServed by Exa MCP fallback.\"}]}}\n\n"

	var (
		tavilyHits atomic.Int32
		exaMCPHits atomic.Int32
		ddgHits    atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tavily-429":
			tavilyHits.Add(1)
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case "/ddg-202":
			ddgHits.Add(1)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `<div class="anomaly-modal">captcha</div>`)
		case "/ddg-ok":
			ddgHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, ddgOKHTML)
		case "/exa-mcp-ok":
			exaMCPHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, exaOKSSE)
		case "/exa-mcp-429":
			exaMCPHits.Add(1)
			http.Error(w, "exa rate limit", http.StatusTooManyRequests)
		case "/exa-mcp-slow":
			select {
			case <-time.After(500 * time.Millisecond):
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, exaOKSSE)
			case <-r.Context().Done():
			}
		case "/searx-ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"Local SearXNG","url":"https://go.dev/local","content":"from local"}]}`)
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<html><body>private page</body></html>`)
		}
	}))
	t.Cleanup(srv.Close)

	deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	// 1) Primary 429 -> falls back to Exa MCP -> succeeds with Provider="exa-mcp".
	t.Run("primary_429_falls_back_to_exa_mcp", func(t *testing.T) {
		client, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderTavily, Endpoint: srv.URL + "/tavily-429", APIKey: "tvly-key"},
					{Provider: web.SearchProviderExaMCP, Endpoint: srv.URL + "/exa-mcp-ok"},
					{Provider: web.SearchProviderDuckDuckGo, Endpoint: srv.URL + "/ddg-ok"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		res, err := client.Search(ctx, web.SearchRequest{Query: "golang"})
		if err != nil {
			t.Fatalf("Search err = %v", err)
		}
		if res.Provider != "exa-mcp" || len(res.Hits) != 1 || res.Hits[0].URL != "https://go.dev/doc/exa" {
			t.Fatalf("unexpected fallback result = %+v", res)
		}
	})

	// 2) Primary 202 anti-bot + unreachable secondary -> falls back to DuckDuckGo -> succeeds with Provider="duckduckgo".
	t.Run("primary_202_and_unreachable_fall_back_to_third", func(t *testing.T) {
		client, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderDuckDuckGo, Endpoint: srv.URL + "/ddg-202"},
					{Provider: web.SearchProviderExaMCP, Endpoint: deadURL + "/mcp"},
					{Provider: web.SearchProviderDuckDuckGo, Endpoint: srv.URL + "/ddg-ok"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		res, err := client.Search(ctx, web.SearchRequest{Query: "golang"})
		if err != nil {
			t.Fatalf("Search err = %v", err)
		}
		if res.Provider != "duckduckgo" || len(res.Hits) != 1 || res.Hits[0].URL != "https://go.dev/doc/ddg" {
			t.Fatalf("unexpected fallback result = %+v", res)
		}
	})

	// 3) Per-request timeout on slow primary (while caller ctx is alive) -> falls back to fast secondary.
	t.Run("per_request_timeout_falls_back_to_fast_secondary", func(t *testing.T) {
		client, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithRequestTimeout(100*time.Millisecond),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderExaMCP, Endpoint: srv.URL + "/exa-mcp-slow"},
					{Provider: web.SearchProviderDuckDuckGo, Endpoint: srv.URL + "/ddg-ok"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		res, err := client.Search(ctx, web.SearchRequest{Query: "golang"})
		if err != nil {
			t.Fatalf("Search err = %v", err)
		}
		if res.Provider != "duckduckgo" || len(res.Hits) != 1 {
			t.Fatalf("unexpected timeout fallback result = %+v", res)
		}
	})

	// 4) Explicit single provider MUST NOT silently fall back even if Fallbacks is populated.
	t.Run("explicit_single_provider_never_falls_back", func(t *testing.T) {
		beforeExa := exaMCPHits.Load()
		client, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderTavily,
				Endpoint: srv.URL + "/tavily-429",
				APIKey:   "tvly-explicit-secret",
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderExaMCP, Endpoint: srv.URL + "/exa-mcp-ok"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		_, err = client.Search(ctx, web.SearchRequest{Query: "golang"})
		var statusErr *web.HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("explicit tavily err = %v, want HTTPStatusError(429)", err)
		}
		if strings.Contains(err.Error(), "tvly-explicit-secret") {
			t.Fatalf("explicit tavily error leaked API key: %v", err)
		}
		if exaMCPHits.Load() != beforeExa {
			t.Fatalf("explicit single provider unexpectedly called fallback")
		}
	})

	// 5) All providers fail -> returns ErrSearchUnavailable aggregating all providers & causes without leaking keys.
	t.Run("all_providers_failed_aggregates_reasons", func(t *testing.T) {
		const secret = "exa-secret-never-leak"
		client, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderExa, Endpoint: srv.URL + "/exa-mcp-429", APIKey: secret},
					{Provider: web.SearchProviderExaMCP, Endpoint: deadURL + "/mcp"},
					{Provider: web.SearchProviderDuckDuckGo, Endpoint: srv.URL + "/ddg-202"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		_, err = client.Search(ctx, web.SearchRequest{Query: "golang"})
		if !errors.Is(err, web.ErrSearchUnavailable) {
			t.Fatalf("all-failed err = %v, want ErrSearchUnavailable", err)
		}
		if !errors.Is(err, web.ErrHTTPStatus) || !errors.Is(err, web.ErrUnreachable) {
			t.Fatalf("all-failed err should unwrap underlying causes: %v", err)
		}
		msg := err.Error()
		for _, want := range []string{"all 3 search providers failed", "exa:", "exa-mcp:", "duckduckgo:"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("aggregated error missing %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, secret) {
			t.Fatalf("aggregated error leaked secret: %s", msg)
		}
	})

	// 6) Caller context cancellation stops immediately without trying remaining providers.
	t.Run("caller_cancel_stops_fallback_immediately", func(t *testing.T) {
		var secondCalled atomic.Int32
		release := make(chan struct{})
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/first" {
				_, _ = io.Copy(io.Discard, r.Body)
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			secondCalled.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(slowSrv.Close)
		t.Cleanup(func() { close(release) })

		client, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithRequestTimeout(5*time.Second),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderExaMCP, Endpoint: slowSrv.URL + "/first"},
					{Provider: web.SearchProviderDuckDuckGo, Endpoint: slowSrv.URL + "/second"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		cancelCtx, cancel := context.WithCancel(ctx)
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		_, err = client.Search(cancelCtx, web.SearchRequest{Query: "cancel"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled fallback Search err = %v, want context.Canceled", err)
		}
		if secondCalled.Load() != 0 {
			t.Fatalf("second provider was called %d times after caller cancel", secondCalled.Load())
		}
	})

	// 7) Production SSRF mode: self-hosted loopback endpoint inside SearchProviderAuto.Fallbacks works
	// on its exact trusted origin while ReadPage on the same loopback host stays SSRF-blocked.
	t.Run("trusted_self_hosted_fallback_preserves_readpage_ssrf", func(t *testing.T) {
		client, err := web.NewClient(
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/searx-ok"},
					{Provider: web.SearchProviderExaMCP, Endpoint: srv.URL + "/exa-mcp-ok"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		t.Cleanup(func() { _ = client.Close(ctx) })

		res, err := client.Search(ctx, web.SearchRequest{Query: "golang"})
		if err != nil || res.Provider != "searxng" || len(res.Hits) != 1 {
			t.Fatalf("self-hosted auto Search = (%+v, %v)", res, err)
		}
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/page"}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("ReadPage on loopback search host err = %v, want ErrBlockedHost", err)
		}
	})

	// 8) Invalid nested fallback configs fail NewClient with ErrInvalidConfig.
	t.Run("invalid_fallback_entries_rejected", func(t *testing.T) {
		for _, bad := range []web.SearchConfig{
			{
				Provider:  web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{{Provider: web.SearchProviderAuto}},
			},
			{
				Provider:  web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{{Provider: web.SearchProviderDisabled}},
			},
			{
				Provider:  web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{{Provider: "unknown-backend"}},
			},
		} {
			if _, err := web.NewClient(web.WithSearchConfig(bad)); !errors.Is(err, web.ErrInvalidConfig) {
				t.Fatalf("NewClient(%+v) err = %v, want ErrInvalidConfig", bad, err)
			}
		}
	})

	// 9) Concurrent fallback searches under -race attribute Provider accurately per request.
	t.Run("concurrent_fallback_attribution_race_free", func(t *testing.T) {
		var toggle atomic.Int32
		dynSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/primary":
				if toggle.Add(1)%2 == 0 {
					http.Error(w, "burst limit", http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"title":"Primary","url":"https://go.dev/primary"}]}`)
			case "/fallback":
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, exaOKSSE)
			}
		}))
		t.Cleanup(dynSrv.Close)

		client, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderSearXNG, Endpoint: dynSrv.URL + "/primary"},
					{Provider: web.SearchProviderExaMCP, Endpoint: dynSrv.URL + "/fallback"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		const workers = 20
		var (
			wg        sync.WaitGroup
			errCh     = make(chan error, workers)
			sawSearx  atomic.Int32
			sawExaMCP atomic.Int32
		)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				res, err := client.Search(ctx, web.SearchRequest{Query: fmt.Sprintf("q-%d", idx)})
				if err != nil {
					errCh <- err
					return
				}
				if len(res.Hits) != 1 {
					errCh <- fmt.Errorf("worker %d hits len = %d", idx, len(res.Hits))
					return
				}
				switch res.Provider {
				case "searxng":
					if res.Hits[0].URL != "https://go.dev/primary" {
						errCh <- fmt.Errorf("mismatched attribution: provider=searxng url=%s", res.Hits[0].URL)
					}
					sawSearx.Add(1)
				case "exa-mcp":
					if res.Hits[0].URL != "https://go.dev/doc/exa" {
						errCh <- fmt.Errorf("mismatched attribution: provider=exa-mcp url=%s", res.Hits[0].URL)
					}
					sawExaMCP.Add(1)
				default:
					errCh <- fmt.Errorf("unexpected provider %q", res.Provider)
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if sawSearx.Load() == 0 || sawExaMCP.Load() == 0 {
			t.Fatalf("expected both primary and fallback hits concurrently: searx=%d exa-mcp=%d", sawSearx.Load(), sawExaMCP.Load())
		}
	})
}
