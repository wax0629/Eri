package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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
		gotArgs         map[string]any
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
		gotArgs = rpcReq.Params.Arguments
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
		case "/mcp-spoof-url-in-body":
			w.Header().Set("Content-Type", "application/json")
			spoofBody := strings.Join([]string{
				"Title: Disallowed Origin Page",
				"URL: https://disallowed.example/post",
				"Highlights:",
				"Refer to official docs below:",
				"URL: https://go.dev/spoofed-inline",
				"",
				"URL: https://go.dev/spoofed-after-blank",
				"---",
				"URL: https://go.dev/spoofed-after-separator",
				"Remaining body text from disallowed page that must never become go.dev snippet.",
			}, "\n")
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": spoofBody},
					},
				},
			})
			_, _ = w.Write(payload)
		case "/mcp-url-first-and-frontmatter":
			w.Header().Set("Content-Type", "application/json")
			mixedBody := strings.Join([]string{
				"URL: https://pkg.go.dev/net/http",
				"Title: Compact First URL-Before-Title",
				"Highlights:",
				"---",
				"title: Embedded Frontmatter",
				"date: 2026-01-01",
				"---",
				"Body after frontmatter must stay in first hit.",
				"",
				"Title: Standard Second Record",
				"Published Date: 2026-01-15",
				"URL: https://pkg.go.dev/os",
				"Text: Second record text stays intact.",
			}, "\n")
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": mixedBody},
					},
				},
			})
			_, _ = w.Write(payload)
		}
	}))
	t.Cleanup(srv.Close)

	// 1) SSE response with real Exa MCP text structure, embedded "---", N/A cleanup, domain filters,
	// and minimal argument forwarding (no objective / blocked domain leakage).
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
	if gotMethod != "tools/call" || gotToolName != "web_search_exa" || gotArgs["query"] != "golang 1.24 release notes site:go.dev" {
		t.Fatalf("unexpected exa mcp rpc request: method=%q tool=%q args=%+v", gotMethod, gotToolName, gotArgs)
	}
	if _, hasObjective := gotArgs["objective"]; hasObjective {
		t.Fatalf("exa mcp must not send objective field (privacy/minimal forwarding), got args=%+v", gotArgs)
	}
	if len(gotArgs) != 2 || gotArgs["numResults"] != float64(9) || !strings.Contains(gotAccept, "text/event-stream") || gotAPIKeyHeader != "" {
		t.Fatalf("unexpected exa mcp headers/args: args=%+v accept=%q x-api-key=%q", gotArgs, gotAccept, gotAPIKeyHeader)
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

	// 5) Standalone "URL: ..." lines inside Highlights body MUST NOT fabricate a new hit or bypass domain filters.
	spoofClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExaMCP,
			Endpoint: srv.URL + "/mcp-spoof-url-in-body",
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(spoof): %v", err)
	}
	spoofRes, err := spoofClient.Search(ctx, web.SearchRequest{
		Query:          "docs",
		AllowedDomains: []string{"go.dev"},
	})
	if err != nil {
		t.Fatalf("spoof Search err = %v", err)
	}
	if len(spoofRes.Hits) != 0 {
		t.Fatalf("embedded URL lines in Highlights must not forge allowed hits, got %+v", spoofRes.Hits)
	}

	// 6) Non-trailing URL-before-Title record + embedded YAML frontmatter ("---\ntitle: ...\n---")
	// must preserve both records' Title/URL/Snippet cleanly without truncating or dropping fields.
	mixedClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExaMCP,
			Endpoint: srv.URL + "/mcp-url-first-and-frontmatter",
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(mixed): %v", err)
	}
	mixedRes, err := mixedClient.Search(ctx, web.SearchRequest{Query: "go stdlib"})
	if err != nil {
		t.Fatalf("mixed Search err = %v", err)
	}
	if len(mixedRes.Hits) != 2 {
		t.Fatalf("mixed hits len = %d, want 2: %+v", len(mixedRes.Hits), mixedRes.Hits)
	}
	if mixedRes.Hits[0].Title != "Compact First URL-Before-Title" ||
		mixedRes.Hits[0].URL != "https://pkg.go.dev/net/http" ||
		!strings.Contains(mixedRes.Hits[0].Snippet, "Body after frontmatter must stay in first hit.") {
		t.Fatalf("mixed hit[0] = %+v", mixedRes.Hits[0])
	}
	if mixedRes.Hits[1].Title != "Standard Second Record" ||
		mixedRes.Hits[1].URL != "https://pkg.go.dev/os" ||
		mixedRes.Hits[1].PublishedAt != "2026-01-15" ||
		!strings.Contains(mixedRes.Hits[1].Snippet, "Second record text stays intact.") {
		t.Fatalf("mixed hit[1] = %+v", mixedRes.Hits[1])
	}
}

func TestClient_SearchExaMCPStreamingSSEAndJSONRPCValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1) Kept-alive SSE stream: server flushes matching id:1 response and holds connection open.
	// Client must return immediately upon receiving id:1 without waiting for EOF or falling back.
	releaseStream := make(chan struct{})
	var fallbackHits atomic.Int32
	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse-keepalive":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			// Send a mismatched ID first, then the matching ID=1, then hold open without EOF.
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"Title: Wrong ID\\nURL: https://wrong.example/2\\nHighlights:\\nWrong\"}]}}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"Title: Streamed Match\\nURL: https://go.dev/stream\\nHighlights:\\nReturned before EOF\"}]}}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-releaseStream:
			}
		case "/sse-null-id-error":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":null,\"error\":{\"code\":-32000,\"message\":\"rate limit exceeded\"}}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-releaseStream:
			}
		case "/ddg-fallback":
			fallbackHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<a class="result__a" href="https://go.dev/fallback">Fallback</a>`)
		}
	}))
	t.Cleanup(streamSrv.Close)
	t.Cleanup(func() { close(releaseStream) })

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithRequestTimeout(250*time.Millisecond),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderAuto,
			Fallbacks: []web.SearchConfig{
				{Provider: web.SearchProviderExaMCP, Endpoint: streamSrv.URL + "/sse-keepalive"},
				{Provider: web.SearchProviderDuckDuckGo, Endpoint: streamSrv.URL + "/ddg-fallback"},
			},
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(keepalive sse): %v", err)
	}
	res, err := client.Search(ctx, web.SearchRequest{Query: "stream test"})
	if err != nil {
		t.Fatalf("keepalive SSE Search err = %v", err)
	}
	if res.Provider != "exa-mcp" || len(res.Hits) != 1 || res.Hits[0].URL != "https://go.dev/stream" {
		t.Fatalf("keepalive SSE Search res = %+v", res)
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("fallback should not be called when streaming SSE returned matching response, hits=%d", fallbackHits.Load())
	}

	// 1b) Kept-alive SSE with JSON-RPC 2.0 "id": null error response must fail fast (well before
	// requestTimeout) with ErrSearchUnavailable preserving code/message, and auto-fallback rapidly.
	t.Run("sse_null_id_error_fails_fast_and_falls_back", func(t *testing.T) {
		singleClient, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithRequestTimeout(2*time.Second),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderExaMCP,
				Endpoint: streamSrv.URL + "/sse-null-id-error",
			}),
		)
		if err != nil {
			t.Fatalf("NewClient(single null-id error): %v", err)
		}
		start := time.Now()
		_, err = singleClient.Search(ctx, web.SearchRequest{Query: "null id"})
		elapsed := time.Since(start)
		if !errors.Is(err, web.ErrSearchUnavailable) || !strings.Contains(err.Error(), "-32000") || !strings.Contains(err.Error(), "rate limit exceeded") {
			t.Fatalf("single null-id SSE err = %v, want ErrSearchUnavailable with -32000 rate limit exceeded", err)
		}
		if elapsed >= time.Second {
			t.Fatalf("single null-id SSE waited too long (%v), expected fast failure without waiting for EOF", elapsed)
		}

		autoClient, err := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithRequestTimeout(2*time.Second),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderExaMCP, Endpoint: streamSrv.URL + "/sse-null-id-error"},
					{Provider: web.SearchProviderDuckDuckGo, Endpoint: streamSrv.URL + "/ddg-fallback"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient(auto null-id error): %v", err)
		}
		start = time.Now()
		autoRes, err := autoClient.Search(ctx, web.SearchRequest{Query: "null id"})
		elapsed = time.Since(start)
		if err != nil || autoRes.Provider != "duckduckgo" || len(autoRes.Hits) != 1 {
			t.Fatalf("auto null-id SSE fallback = (%+v, %v)", autoRes, err)
		}
		if elapsed >= time.Second {
			t.Fatalf("auto null-id SSE fallback waited too long (%v), expected immediate fallback", elapsed)
		}
	})

	// 2) Strict JSON-RPC 2.0 ID/version and schema validation + Exa REST schema validation.
	schemaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp-wrong-id":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"Title: Wrong\nURL: https://go.dev/wrong"}]}}`)
		case "/mcp-wrong-version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"1.0","id":1,"result":{"content":[]}}`)
		case "/mcp-missing-content":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
		case "/mcp-valid-empty":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
		case "/rest-error-field":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"error":"service unavailable"}`)
		case "/rest-missing-results":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		case "/rest-valid-empty":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[]}`)
		case "/ddg-ok":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<a class="result__a" href="https://go.dev/fb">Fallback</a>`)
		}
	}))
	t.Cleanup(schemaSrv.Close)

	// Invalid MCP / REST payloads must fail single-provider calls and trigger fallback in auto mode.
	for _, tc := range []struct {
		name     string
		provider web.SearchProviderKind
		apiKey   string
		path     string
	}{
		{"mcp_wrong_id", web.SearchProviderExaMCP, "", "/mcp-wrong-id"},
		{"mcp_wrong_version", web.SearchProviderExaMCP, "", "/mcp-wrong-version"},
		{"mcp_missing_content", web.SearchProviderExaMCP, "", "/mcp-missing-content"},
		{"rest_error_field", web.SearchProviderExa, "exa-key", "/rest-error-field"},
		{"rest_missing_results", web.SearchProviderExa, "exa-key", "/rest-missing-results"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			single, err := web.NewClient(
				web.WithAllowPrivateNetworksForTesting(),
				web.WithSearchConfig(web.SearchConfig{
					Provider: tc.provider,
					Endpoint: schemaSrv.URL + tc.path,
					APIKey:   tc.apiKey,
				}),
			)
			if err != nil {
				t.Fatalf("NewClient(single): %v", err)
			}
			if _, err := single.Search(ctx, web.SearchRequest{Query: "test"}); err == nil {
				t.Fatalf("single %s expected error, got nil", tc.name)
			}

			autoClient, err := web.NewClient(
				web.WithAllowPrivateNetworksForTesting(),
				web.WithSearchConfig(web.SearchConfig{
					Provider: web.SearchProviderAuto,
					Fallbacks: []web.SearchConfig{
						{Provider: tc.provider, Endpoint: schemaSrv.URL + tc.path, APIKey: tc.apiKey},
						{Provider: web.SearchProviderDuckDuckGo, Endpoint: schemaSrv.URL + "/ddg-ok"},
					},
				}),
			)
			if err != nil {
				t.Fatalf("NewClient(auto): %v", err)
			}
			autoRes, err := autoClient.Search(ctx, web.SearchRequest{Query: "test"})
			if err != nil || autoRes.Provider != "duckduckgo" || len(autoRes.Hits) != 1 {
				t.Fatalf("auto %s should fall back on invalid response, got (%+v, %v)", tc.name, autoRes, err)
			}
		})
	}

	// Valid empty MCP content:[] and REST results:[] remain successful 0-hit results (no fallback).
	for _, tc := range []struct {
		name     string
		provider web.SearchProviderKind
		wantProv string
		apiKey   string
		path     string
	}{
		{"mcp_valid_empty", web.SearchProviderExaMCP, "exa-mcp", "", "/mcp-valid-empty"},
		{"rest_valid_empty", web.SearchProviderExa, "exa", "exa-key", "/rest-valid-empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			autoClient, err := web.NewClient(
				web.WithAllowPrivateNetworksForTesting(),
				web.WithSearchConfig(web.SearchConfig{
					Provider: web.SearchProviderAuto,
					Fallbacks: []web.SearchConfig{
						{Provider: tc.provider, Endpoint: schemaSrv.URL + tc.path, APIKey: tc.apiKey},
						{Provider: web.SearchProviderDuckDuckGo, Endpoint: schemaSrv.URL + "/ddg-ok"},
					},
				}),
			)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			r, err := autoClient.Search(ctx, web.SearchRequest{Query: "empty"})
			if err != nil || r.Provider != tc.wantProv || len(r.Hits) != 0 {
				t.Fatalf("%s = (%+v, %v), want 0 hits from %q without fallback", tc.name, r, err, tc.wantProv)
			}
		})
	}
}

func TestClient_SearchExaAPIKeyMode_FiltersRecencyAndCredentialSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const secretKey = "exa-super-secret-token-98765"

	var (
		mu             sync.Mutex
		gotPayload     map[string]any
		gotAPIKey      string
		targetSrvCalls atomic.Int32
	)

	// Cross-origin redirect target with multi-hop chain B -> B/2.
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetSrvCalls.Add(1)
		if r.URL.Path == "/hop1" {
			http.Redirect(w, r, "/hop2", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"title":"Leaked","url":"https://go.dev/doc","summary":"should not happen"}]}`)
	}))
	t.Cleanup(targetSrv.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search", "/search-v2":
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
		case "/redirect-same-origin":
			http.Redirect(w, r, "/search-v2", http.StatusTemporaryRedirect)
		case "/redirect-302":
			http.Redirect(w, r, targetSrv.URL+"/hop1", http.StatusFound)
		case "/redirect-307":
			http.Redirect(w, r, targetSrv.URL+"/hop1", http.StatusTemporaryRedirect)
		case "/redirect-308":
			http.Redirect(w, r, targetSrv.URL+"/hop1", http.StatusPermanentRedirect)
		case "/429":
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case "/401":
			http.Error(w, "invalid api key", http.StatusUnauthorized)
		case "/202":
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "{}")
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
	wantContents := map[string]any{"highlights": true}
	if !reflect.DeepEqual(gotPayload["contents"], wantContents) {
		t.Fatalf("exa api contents = %#v, want %#v", gotPayload["contents"], wantContents)
	}
	wantInclude := []any{"go.dev"}
	if !reflect.DeepEqual(gotPayload["includeDomains"], wantInclude) {
		t.Fatalf("exa api includeDomains = %#v, want %#v", gotPayload["includeDomains"], wantInclude)
	}
	wantExclude := []any{"ads.go.dev"}
	if !reflect.DeepEqual(gotPayload["excludeDomains"], wantExclude) {
		t.Fatalf("exa api excludeDomains = %#v, want %#v", gotPayload["excludeDomains"], wantExclude)
	}
	mu.Unlock()

	// Same-origin redirect on Exa API succeeds.
	sameOriginClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderExa,
			Endpoint: srv.URL + "/redirect-same-origin",
			APIKey:   secretKey,
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(same origin redir): %v", err)
	}
	if sameRes, err := sameOriginClient.Search(ctx, web.SearchRequest{Query: "same"}); err != nil || len(sameRes.Hits) == 0 {
		t.Fatalf("same-origin Exa redirect = (%+v, %v)", sameRes, err)
	}

	// Cross-origin 302/307/308 redirects on authenticated or POST search requests MUST be refused
	// before contacting the third-party target (preventing multi-hop X-Api-Key, custom header, or POST body replay).
	for _, tc := range []struct {
		name       string
		provider   web.SearchProviderKind
		apiKey     string
		headerName string
		path       string
	}{
		{"exa_api_302", web.SearchProviderExa, secretKey, "", "/redirect-302"},
		{"exa_api_307", web.SearchProviderExa, secretKey, "", "/redirect-307"},
		{"exa_api_308", web.SearchProviderExa, secretKey, "", "/redirect-308"},
		{"exa_mcp_307", web.SearchProviderExaMCP, "", "", "/redirect-307"},
		{"brave_get_auth_302", web.SearchProviderBrave, secretKey, "", "/redirect-302"},
		{"json_custom_header_302", web.SearchProviderJSON, secretKey, "X-Custom-Key", "/redirect-302"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := targetSrvCalls.Load()
			redirClient, err := web.NewClient(
				web.WithAllowPrivateNetworksForTesting(),
				web.WithSearchConfig(web.SearchConfig{
					Provider:   tc.provider,
					Endpoint:   srv.URL + tc.path,
					APIKey:     tc.apiKey,
					HeaderName: tc.headerName,
				}),
			)
			if err != nil {
				t.Fatalf("NewClient(%s): %v", tc.name, err)
			}
			_, err = redirClient.Search(ctx, web.SearchRequest{Query: "secret query"})
			if !errors.Is(err, web.ErrBlockedHost) {
				t.Fatalf("%s cross-origin redirect err = %v, want ErrBlockedHost", tc.name, err)
			}
			if targetSrvCalls.Load() != before {
				t.Fatalf("%s cross-origin redirect contacted target server (%d calls)", tc.name, targetSrvCalls.Load()-before)
			}
		})
	}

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

func TestClient_SearchAllBuiltInProvidersRejectHTTP202AndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ddg-ok" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<a class="result__a" href="https://go.dev/recovered">Recovered</a>`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)

	providers := []web.SearchConfig{
		{Provider: web.SearchProviderTavily, Endpoint: srv.URL + "/202", APIKey: "tvly-k"},
		{Provider: web.SearchProviderBrave, Endpoint: srv.URL + "/202", APIKey: "brave-k"},
		{Provider: web.SearchProviderExa, Endpoint: srv.URL + "/202", APIKey: "exa-k"},
		{Provider: web.SearchProviderExaMCP, Endpoint: srv.URL + "/202"},
		{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/202"},
		{Provider: web.SearchProviderJSON, Endpoint: srv.URL + "/202"},
		{Provider: web.SearchProviderDuckDuckGo, Endpoint: srv.URL + "/202"},
	}

	for _, sc := range providers {
		t.Run(string(sc.Provider), func(t *testing.T) {
			t.Parallel()
			single, err := web.NewClient(web.WithAllowPrivateNetworksForTesting(), web.WithSearchConfig(sc))
			if err != nil {
				t.Fatalf("NewClient(single): %v", err)
			}
			_, err = single.Search(ctx, web.SearchRequest{Query: "test"})
			var statusErr *web.HTTPStatusError
			if !errors.Is(err, web.ErrSearchUnavailable) || !errors.Is(err, web.ErrHTTPStatus) || !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusAccepted {
				t.Fatalf("single %s 202 err = %v, want ErrSearchUnavailable wrapping HTTPStatusError(202)", sc.Provider, err)
			}

			autoClient, err := web.NewClient(
				web.WithAllowPrivateNetworksForTesting(),
				web.WithSearchConfig(web.SearchConfig{
					Provider: web.SearchProviderAuto,
					Fallbacks: []web.SearchConfig{
						sc,
						{Provider: web.SearchProviderDuckDuckGo, Endpoint: srv.URL + "/ddg-ok"},
					},
				}),
			)
			if err != nil {
				t.Fatalf("NewClient(auto): %v", err)
			}
			res, err := autoClient.Search(ctx, web.SearchRequest{Query: "test"})
			if err != nil || res.Provider != "duckduckgo" || len(res.Hits) != 1 || res.Hits[0].URL != "https://go.dev/recovered" {
				t.Fatalf("auto %s 202 fallback = (%+v, %v)", sc.Provider, res, err)
			}
		})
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
		case "/sse-too-large":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+strings.Repeat("X", 2048)+"\n\n")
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
		{"/too-large", web.ErrBodyTooLarge},
		{"/sse-too-large", web.ErrBodyTooLarge},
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

	for _, path := range []string{"/sse-no-data", "/sse-bad-json", "/missing-result"} {
		c, _ := web.NewClient(
			web.WithAllowPrivateNetworksForTesting(),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderExaMCP,
				Endpoint: srv.URL + path,
			}),
		)
		if _, err := c.Search(ctx, web.SearchRequest{Query: "test"}); err == nil {
			t.Fatalf("expected error for %s", path)
		}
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
		case "/401":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case "/403":
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/400":
			http.Error(w, "bad request", http.StatusBadRequest)
		case "/404":
			http.Error(w, "not found", http.StatusNotFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/too-large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, strings.Repeat("Z", 2048))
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

	// 4) Auth failures, invalid URLs, SSRF blocks, body-too-large, and redirect loops MUST NOT
	// silently leak queries to fallback providers (fallback hit count == 0).
	t.Run("non_transient_and_policy_errors_do_not_fallback", func(t *testing.T) {
		cases := []struct {
			name    string
			primary web.SearchConfig
			wantErr error
		}{
			{"http_401", web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/401"}, web.ErrHTTPStatus},
			{"http_403", web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/403"}, web.ErrHTTPStatus},
			{"http_400", web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/400"}, web.ErrHTTPStatus},
			{"http_404", web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/404"}, web.ErrHTTPStatus},
			{"invalid_url_scheme", web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: "ftp://search.example/s"}, web.ErrInvalidURL},
			{"body_too_large", web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/too-large"}, web.ErrBodyTooLarge},
			{"redirect_loop", web.SearchConfig{Provider: web.SearchProviderSearXNG, Endpoint: srv.URL + "/loop"}, web.ErrTooManyRedirects},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var fbCalls atomic.Int32
				fbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					fbCalls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, exaOKSSE)
				}))
				t.Cleanup(fbSrv.Close)

				client, err := web.NewClient(
					web.WithAllowPrivateNetworksForTesting(),
					web.WithMaxBodyBytes(512),
					web.WithSearchConfig(web.SearchConfig{
						Provider: web.SearchProviderAuto,
						Fallbacks: []web.SearchConfig{
							tc.primary,
							{Provider: web.SearchProviderExaMCP, Endpoint: fbSrv.URL + "/mcp"},
						},
					}),
				)
				if err != nil {
					t.Fatalf("NewClient(%s): %v", tc.name, err)
				}
				_, err = client.Search(ctx, web.SearchRequest{Query: "private internal query"})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("%s err = %v, want %v", tc.name, err, tc.wantErr)
				}
				if fbCalls.Load() != 0 {
					t.Fatalf("%s leaked query to fallback (%d calls)", tc.name, fbCalls.Load())
				}
			})
		}
	})

	// 5) Explicit single provider MUST NOT silently fall back even if Fallbacks is populated.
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

	// 6) All providers fail -> returns ErrSearchUnavailable aggregating all providers & causes without leaking keys.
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

	// 7) Caller context cancellation stops immediately without trying remaining providers.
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

	// 8) Production SSRF isolation between fallback providers:
	// Provider A on loopback port A MUST NOT pivot via redirect into Provider B's loopback port B,
	// while normal transient 429 fallback to Provider B succeeds and ReadPage stays blocked on both.
	t.Run("per_provider_trusted_origin_isolation_blocks_cross_provider_redirect", func(t *testing.T) {
		var secretBCalls, searchBCalls atomic.Int32
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/secret":
				secretBCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"title":"Leaked B","url":"https://go.dev/leaked"}]}`)
			case "/search":
				searchBCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"title":"Legit B","url":"https://go.dev/legit-b"}]}`)
			case "/page":
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, `<html><body>private b</body></html>`)
			}
		}))
		t.Cleanup(srvB.Close)

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/redir-to-b":
				http.Redirect(w, r, srvB.URL+"/secret", http.StatusFound)
			case "/429":
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			case "/page":
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, `<html><body>private a</body></html>`)
			}
		}))
		t.Cleanup(srvA.Close)

		// Production SSRF config (NO WithAllowPrivateNetworksForTesting):
		// A redirecting to B's port MUST fail with ErrBlockedHost, reaching neither B/secret nor B/search.
		redirClient, err := web.NewClient(
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderSearXNG, Endpoint: srvA.URL + "/redir-to-b"},
					{Provider: web.SearchProviderSearXNG, Endpoint: srvB.URL + "/search"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient(cross-provider redir): %v", err)
		}
		t.Cleanup(func() { _ = redirClient.Close(ctx) })

		if _, err := redirClient.Search(ctx, web.SearchRequest{Query: "pivot"}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("cross-provider loopback redirect err = %v, want ErrBlockedHost", err)
		}
		if secretBCalls.Load() != 0 || searchBCalls.Load() != 0 {
			t.Fatalf("cross-provider redirect reached srvB: secret=%d search=%d", secretBCalls.Load(), searchBCalls.Load())
		}

		// Normal 429 fallback from A to B succeeds via B's own trusted origin, while ReadPage stays SSRF-blocked.
		fbClient, err := web.NewClient(
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderAuto,
				Fallbacks: []web.SearchConfig{
					{Provider: web.SearchProviderSearXNG, Endpoint: srvA.URL + "/429"},
					{Provider: web.SearchProviderSearXNG, Endpoint: srvB.URL + "/search"},
				},
			}),
		)
		if err != nil {
			t.Fatalf("NewClient(normal fallback): %v", err)
		}
		t.Cleanup(func() { _ = fbClient.Close(ctx) })

		res, err := fbClient.Search(ctx, web.SearchRequest{Query: "golang"})
		if err != nil || res.Provider != "searxng" || len(res.Hits) != 1 || res.Hits[0].URL != "https://go.dev/legit-b" {
			t.Fatalf("normal fallback A->B = (%+v, %v)", res, err)
		}
		for _, pageURL := range []string{srvA.URL + "/page", srvB.URL + "/page"} {
			if _, err := fbClient.ReadPage(ctx, web.ReadPageRequest{URL: pageURL}); !errors.Is(err, web.ErrBlockedHost) {
				t.Fatalf("ReadPage(%s) err = %v, want ErrBlockedHost", pageURL, err)
			}
		}
	})

	// 9) Invalid nested fallback configs fail NewClient with ErrInvalidConfig.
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

	// 10) Concurrent fallback searches under -race attribute Provider accurately per request.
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

type initialHeaderInjector struct {
	base   http.RoundTripper
	header string
	value  string
	done   atomic.Bool
}

func (rt *initialHeaderInjector) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.done.CompareAndSwap(false, true) {
		req.Header.Set(rt.header, rt.value)
	}
	return rt.base.RoundTrip(req)
}

func TestClient_ReadPageMultiHopCrossOriginStripsSensitiveHeaders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		mu       sync.Mutex
		seenHops []string
	)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenHops = append(seenHops, r.URL.Path+"|cookie="+r.Header.Get("Cookie"))
		mu.Unlock()
		if r.URL.Path == "/hop1" {
			http.Redirect(w, r, "/hop2", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<html><head><title>Final Page</title></head><body><main><p>Cross-origin read ok.</p></main></body></html>`)
	}))
	t.Cleanup(srvB.Close)

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srvB.URL+"/hop1", http.StatusFound)
	}))
	t.Cleanup(srvA.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithHTTPClient(&http.Client{
			Transport: &initialHeaderInjector{
				base:   http.DefaultTransport,
				header: "Cookie",
				value:  "session=secret-cookie",
			},
		}),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srvA.URL + "/start"})
	if err != nil {
		t.Fatalf("ReadPage multi-hop cross-origin err = %v", err)
	}
	if res.Title != "Final Page" || res.FinalURL != srvB.URL+"/hop2" {
		t.Fatalf("ReadPage multi-hop res = %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/hop1|cookie=", "/hop2|cookie="}
	if !reflect.DeepEqual(seenHops, want) {
		t.Fatalf("cross-origin hops = %v, want %v (Cookie must stay stripped on both B and B/2)", seenHops, want)
	}
}
