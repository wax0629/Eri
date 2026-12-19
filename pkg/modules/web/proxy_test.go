package web_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/modules/web"
)

func TestProxyConfigFromEnvWithLookup(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		env       map[string]string
		nilLookup bool
		want      web.ProxyConfig
	}{
		{
			name:      "nil_lookup_defaults_direct",
			nilLookup: true,
			want:      web.ProxyConfig{Direct: true},
		},
		{
			name: "empty_env_defaults_direct",
			env:  map[string]string{},
			want: web.ProxyConfig{Direct: true},
		},
		{
			name: "standard_https_proxy_only",
			env: map[string]string{
				"HTTPS_PROXY": "http://127.0.0.1:7897",
				"NO_PROXY":    "localhost,.corp.local",
			},
			want: web.ProxyConfig{
				HTTPSProxy: "http://127.0.0.1:7897",
				NoProxy:    "localhost,.corp.local",
			},
		},
		{
			name: "lowercase_standard_proxy_fallback",
			env: map[string]string{
				"http_proxy":  "http://127.0.0.1:8080",
				"https_proxy": "http://127.0.0.1:8443",
				"no_proxy":    "10.0.0.0/8",
			},
			want: web.ProxyConfig{
				HTTPProxy:  "http://127.0.0.1:8080",
				HTTPSProxy: "http://127.0.0.1:8443",
				NoProxy:    "10.0.0.0/8",
			},
		},
		{
			name: "all_proxy_fills_missing_scheme_proxies",
			env: map[string]string{
				"HTTPS_PROXY": "http://127.0.0.1:7897",
				"all_proxy":   "socks5h://127.0.0.1:1080",
			},
			want: web.ProxyConfig{
				HTTPProxy:  "socks5h://127.0.0.1:1080",
				HTTPSProxy: "http://127.0.0.1:7897",
			},
		},
		{
			name: "eri_web_proxy_overrides_standard_env",
			env: map[string]string{
				web.EnvProxy:   "http://127.0.0.1:9000",
				web.EnvNoProxy: "direct.example",
				"HTTP_PROXY":   "http://127.0.0.1:1111",
				"HTTPS_PROXY":  "http://127.0.0.1:2222",
				"NO_PROXY":     "ignored.example",
			},
			want: web.ProxyConfig{
				HTTPProxy:  "http://127.0.0.1:9000",
				HTTPSProxy: "http://127.0.0.1:9000",
				NoProxy:    "direct.example",
			},
		},
		{
			name: "eri_web_proxy_direct_disables_standard_env",
			env: map[string]string{
				web.EnvProxy:  "direct",
				"HTTP_PROXY":  "http://127.0.0.1:7897",
				"HTTPS_PROXY": "http://127.0.0.1:7897",
				"ALL_PROXY":   "socks5://127.0.0.1:1080",
			},
			want: web.ProxyConfig{Direct: true},
		},
		{
			name: "eri_web_proxy_none_and_off_sentinels",
			env: map[string]string{
				web.EnvProxy:  "OFF",
				"HTTPS_PROXY": "http://127.0.0.1:7897",
			},
			want: web.ProxyConfig{Direct: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var lookup func(string) string
			if !tc.nilLookup {
				lookup = func(k string) string { return tc.env[k] }
			}
			got := web.ProxyConfigFromEnvWithLookup(lookup)
			if got != tc.want {
				t.Fatalf("ProxyConfigFromEnvWithLookup() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestClient_ProxyOptionValidationAndCredentialRedaction(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opt  web.ClientOption
	}{
		{"empty_proxy_url", web.WithProxyURL("   ")},
		{"unsupported_ftp_scheme", web.WithProxyURL("ftp://127.0.0.1:21")},
		{"unsupported_file_scheme", web.WithProxyURL("file:///etc/passwd")},
		{"missing_host", web.WithProxyURL("http://")},
		{"invalid_port_high", web.WithProxyURL("http://127.0.0.1:70000")},
		{"invalid_port_zero", web.WithProxyURL("http://127.0.0.1:0")},
		{"control_char", web.WithProxyURL("http://127.0.0.1:7897\n")},
		{"whitespace_in_url", web.WithProxyURL("http://127.0.0.1:7897 /bad")},
		{"bad_https_proxy_in_config", web.WithProxyConfig(web.ProxyConfig{HTTPSProxy: "gopher://127.0.0.1:70"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := web.NewClient(tc.opt); !errors.Is(err, web.ErrInvalidConfig) {
				t.Fatalf("NewClient(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}

	// Malformed proxy URLs containing credentials must not leak secrets in error messages.
	const secretPass = "top-secret-proxy-password"
	_, err := web.NewClient(web.WithProxyURL("http://alice:" + secretPass + "@127.0.0.1:badport"))
	if !errors.Is(err, web.ErrInvalidConfig) {
		t.Fatalf("malformed auth proxy err = %v, want ErrInvalidConfig", err)
	}
	if strings.Contains(err.Error(), secretPass) {
		t.Fatalf("proxy config error leaked credentials: %q", err.Error())
	}

	// Valid shorthand, socks5, socks5h, and direct sentinel options construct cleanly.
	for _, valid := range []string{
		"127.0.0.1:7897",
		"http://127.0.0.1:7897",
		"https://proxy.example:8443",
		"socks5://127.0.0.1:1080",
		"socks5h://[::1]:1080",
		"direct",
		"none",
		"off",
	} {
		c, err := web.NewClient(web.WithProxyURL(valid))
		if err != nil {
			t.Fatalf("NewClient(WithProxyURL(%q)) unexpected err = %v", valid, err)
		}
		_ = c.Close(context.Background())
	}
}

type localProxyFixture struct {
	proxySrv       *httptest.Server
	tlsOrigin      *httptest.Server
	mu             sync.Mutex
	connectTargets []string
	httpTargets    []string
}

func newLocalProxyFixture(t *testing.T, tlsHandler http.Handler, httpHandler http.Handler) *localProxyFixture {
	t.Helper()

	f := &localProxyFixture{}
	if tlsHandler != nil {
		f.tlsOrigin = httptest.NewTLSServer(tlsHandler)
		t.Cleanup(f.tlsOrigin.Close)
	}

	f.proxySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			f.mu.Lock()
			f.connectTargets = append(f.connectTargets, r.Host)
			f.mu.Unlock()
			if f.tlsOrigin == nil {
				http.Error(w, "no tls backend", http.StatusBadGateway)
				return
			}
			upstream, err := net.DialTimeout("tcp", f.tlsOrigin.Listener.Addr().String(), 2*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				_ = upstream.Close()
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			clientConn, _, err := hj.Hijack()
			if err != nil {
				_ = upstream.Close()
				return
			}
			_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
			go func() {
				defer func() { _ = upstream.Close() }()
				defer func() { _ = clientConn.Close() }()
				_, _ = io.Copy(upstream, clientConn)
			}()
			go func() {
				defer func() { _ = clientConn.Close() }()
				defer func() { _ = upstream.Close() }()
				_, _ = io.Copy(clientConn, upstream)
			}()
			return
		}

		f.mu.Lock()
		f.httpTargets = append(f.httpTargets, r.URL.String())
		f.mu.Unlock()
		if httpHandler != nil {
			httpHandler.ServeHTTP(w, r)
			return
		}
		http.Error(w, "unexpected http proxy request", http.StatusBadGateway)
	}))
	t.Cleanup(f.proxySrv.Close)

	return f
}

func (f *localProxyFixture) resetCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connectTargets = nil
	f.httpTargets = nil
}

func (f *localProxyFixture) counts() (connects []string, https []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	connects = append([]string(nil), f.connectTargets...)
	https = append([]string(nil), f.httpTargets...)
	return connects, https
}

func TestClient_TrustedProxySupportsDefaultSearchAndPublicReadWhileEnforcingSSRF(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const ddgHTML = `<!DOCTYPE html>
<html>
<body>
  <div class="result results_links">
    <h2 class="result__title">
      <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fdocs.example.com%2Fguide">Example Go Agent Guide</a>
    </h2>
    <div class="result__snippet">Proxied search works cleanly.</div>
  </div>
</body>
</html>`

	const exaMCPSSE = "event: message\n" +
		`data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"Title: Example Go Agent Guide\nURL: https://docs.example.com/guide\nPublished: 2026-01-01\nHighlights:\nProxied Exa MCP search works cleanly."}]}}` + "\n\n"

	tlsOriginHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/mcp":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, exaMCPSSE)
		case strings.HasPrefix(r.URL.Path, "/html"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, ddgHTML)
		case r.URL.Path == "/guide":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><head><title>Proxied HTTPS Guide</title></head><body><main><p>Fetched via trusted CONNECT proxy.</p></main></body></html>`)
		case r.URL.Path == "/redir-public":
			http.Redirect(w, r, "https://docs.example.com/guide", http.StatusFound)
		case r.URL.Path == "/redir-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case r.URL.Path == "/redir-loopback":
			http.Redirect(w, r, "http://127.0.0.1:8080/admin", http.StatusFound)
		case r.URL.Path == "/redir-localhost":
			http.Redirect(w, r, "http://localhost:8080/secret", http.StatusFound)
		case r.URL.Path == "/redir-fakeip":
			http.Redirect(w, r, "http://198.18.0.10/internal", http.StatusFound)
		case r.URL.Path == "/redir-file":
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/loop-a":
			http.Redirect(w, r, "/loop-b", http.StatusFound)
		case r.URL.Path == "/loop-b":
			http.Redirect(w, r, "/loop-a", http.StatusFound)
		case r.URL.Path == "/too-large":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, strings.Repeat("A", 2048))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	httpForwardHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/http-page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><head><title>Proxied HTTP Page</title></head><body><p>Fetched via HTTP forward proxy.</p></body></html>`)
		case "/hop1":
			http.Redirect(w, r, "http://docs.example.com/hop2", http.StatusFound)
		case "/hop2":
			http.Redirect(w, r, "http://docs.example.com/hop3", http.StatusFound)
		case "/hop3":
			http.Redirect(w, r, "http://docs.example.com/http-page", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	fx := newLocalProxyFixture(t, tlsOriginHandler, httpForwardHandler)

	// Production security config (NO WithAllowPrivateNetworksForTesting!):
	// Only inject test TLS InsecureSkipVerify on a bare Transport (no custom dialer), which buildHTTPClient
	// still hardens with newSafeDialContext + resolvedProxy.
	client, err := web.NewClient(
		web.WithProxyURL(fx.proxySrv.URL),
		web.WithMaxRedirects(2),
		web.WithMaxBodyBytes(1024),
		web.WithHTTPClient(&http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(trusted proxy): %v", err)
	}
	t.Cleanup(func() { _ = client.Close(ctx) })

	// 1) Default keyless search (Exa MCP -> DuckDuckGo fallback) succeeds via Exa MCP through proxy.
	searchRes, err := client.Search(ctx, web.SearchRequest{Query: "eri go agent"})
	if err != nil {
		t.Fatalf("proxied default Search err = %v", err)
	}
	if searchRes.Provider != "exa-mcp" || len(searchRes.Hits) != 1 || searchRes.Hits[0].URL != "https://docs.example.com/guide" {
		t.Fatalf("proxied Search res = %+v", searchRes)
	}

	// 2) Public HTTPS and HTTP webpage reads succeed through proxy.
	httpsRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "https://docs.example.com/guide"})
	if err != nil {
		t.Fatalf("proxied HTTPS ReadPage err = %v", err)
	}
	if httpsRes.Title != "Proxied HTTPS Guide" || !strings.Contains(httpsRes.Content, "Fetched via trusted CONNECT proxy.") || httpsRes.SourceTrust != web.SourceTrustUntrustedExternalWeb {
		t.Fatalf("proxied HTTPS ReadPage = %+v", httpsRes)
	}

	httpRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://docs.example.com/http-page"})
	if err != nil {
		t.Fatalf("proxied HTTP ReadPage err = %v", err)
	}
	if httpRes.Title != "Proxied HTTP Page" || !strings.Contains(httpRes.Content, "Fetched via HTTP forward proxy.") {
		t.Fatalf("proxied HTTP ReadPage = %+v", httpRes)
	}

	// Verify requests genuinely traversed the local proxy.
	connects, https := fx.counts()
	if len(connects) < 2 || len(https) < 1 {
		t.Fatalf("expected requests through proxy, got connects=%v http=%v", connects, https)
	}

	// Public-to-public redirect works and records FinalURL.
	redirOK, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "https://docs.example.com/redir-public", NoCache: true})
	if err != nil || redirOK.FinalURL != "https://docs.example.com/guide" {
		t.Fatalf("proxied public redirect = (%+v, %v)", redirOK, err)
	}

	// 3) Even in proxy mode, private/loopback/link-local/Fake-IP literals, localhost/.local/.internal,
	// and non-http(s) schemes must be rejected BEFORE any request reaches the proxy.
	fx.resetCounts()
	for _, blockedURL := range []string{
		fx.proxySrv.URL + "/secret",
		"http://localhost/admin",
		"http://sub.localhost/admin",
		"http://printer.local/status",
		"http://metadata.internal/latest",
		"http://127.0.0.1:8080/",
		"http://10.0.0.1/",
		"http://172.16.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://198.18.0.1/",
		"http://100.64.0.1/",
		"http://[::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://[fe80::1]/",
		"http://[fc00::1]/",
	} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: blockedURL}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("proxy mode ReadPage(%q) err = %v, want ErrBlockedHost", blockedURL, err)
		}
	}
	for _, badURL := range []string{
		"file:///etc/passwd",
		"ftp://docs.example.com/a",
		"https://" + "u" + ":" + "p@docs.example.com/",
	} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: badURL}); !errors.Is(err, web.ErrInvalidURL) {
			t.Fatalf("proxy mode ReadPage(%q) err = %v, want ErrInvalidURL", badURL, err)
		}
	}
	connects, https = fx.counts()
	if len(connects) != 0 || len(https) != 0 {
		t.Fatalf("blocked URLs leaked to proxy: connects=%v http=%v", connects, https)
	}

	// 4) Redirects from public sites to private/loopback/Fake-IP/non-http(s), loops, redirect limits,
	// and oversized responses remain strictly enforced in proxy mode.
	for _, p := range []string{"/redir-metadata", "/redir-loopback", "/redir-localhost", "/redir-fakeip"} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "https://docs.example.com" + p}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("proxy mode redirect %s err = %v, want ErrBlockedHost", p, err)
		}
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "https://docs.example.com/redir-file"}); !errors.Is(err, web.ErrInvalidURL) {
		t.Fatalf("proxy mode redirect /redir-file err = %v, want ErrInvalidURL", err)
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "https://docs.example.com/loop-a"}); !errors.Is(err, web.ErrTooManyRedirects) {
		t.Fatalf("proxy mode redirect loop err = %v, want ErrTooManyRedirects", err)
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://docs.example.com/hop1"}); !errors.Is(err, web.ErrTooManyRedirects) {
		t.Fatalf("proxy mode max redirects err = %v, want ErrTooManyRedirects", err)
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "https://docs.example.com/too-large"}); !errors.Is(err, web.ErrBodyTooLarge) {
		t.Fatalf("proxy mode body limit err = %v, want ErrBodyTooLarge", err)
	}
}

func TestClient_ProxyNoProxyBypassAndSelfHostedSearchPreserveDialSSRF(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Local SearXNG server on loopback (must bypass external proxy automatically).
	var searxHits atomic.Int32
	searxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		searxHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"title":"Local SearXNG","url":"https://go.dev/doc"}]}`)
	}))
	t.Cleanup(searxSrv.Close)

	// Proxy server that redirects public.example -> direct.example (which is in NO_PROXY).
	fx := newLocalProxyFixture(t, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir-to-noproxy":
			http.Redirect(w, r, "http://direct.example/secret", http.StatusFound)
		case "/ok":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "proxied ok")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	client, err := web.NewClient(
		web.WithProxyConfig(web.ProxyConfig{
			HTTPProxy:  fx.proxySrv.URL,
			HTTPSProxy: fx.proxySrv.URL,
			NoProxy:    "direct.example, .bypass.example, 203.0.113.0/24",
		}),
		web.WithLookupIP(func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "direct.example":
				return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
			case "sub.bypass.example":
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			default:
				return nil, fmt.Errorf("unexpected direct lookup for %q", host)
			}
		}),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderSearXNG,
			Endpoint: searxSrv.URL + "/search",
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(no_proxy): %v", err)
	}
	t.Cleanup(func() { _ = client.Close(ctx) })

	// 1) Self-hosted loopback SearXNG bypasses the proxy and succeeds; ReadPage on same host stays blocked.
	searchRes, err := client.Search(ctx, web.SearchRequest{Query: "golang"})
	if err != nil || len(searchRes.Hits) != 1 || searxHits.Load() != 1 {
		t.Fatalf("self-hosted SearXNG under proxy = (%+v, %v) hits=%d", searchRes, err, searxHits.Load())
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: searxSrv.URL + "/search"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("ReadPage on self-hosted SearXNG err = %v, want ErrBlockedHost", err)
	}
	if connects, https := fx.counts(); len(connects) != 0 || len(https) != 0 {
		t.Fatalf("loopback SearXNG should not traverse proxy, got connects=%v http=%v", connects, https)
	}

	// 1b) Self-hosted Tailscale MagicDNS (*.ts.net) and single-label container trusted search origins
	// also bypass external outbound proxies without leaking search queries or API keys.
	_, searxPort, _ := net.SplitHostPort(strings.TrimPrefix(searxSrv.URL, "http://"))
	for _, ep := range []string{
		"http://searxng.tail1234.ts.net:" + searxPort + "/search",
		"http://searxng:" + searxPort + "/search",
		"http://searxng.home.arpa:" + searxPort + "/search",
	} {
		fx.resetCounts()
		beforeHits := searxHits.Load()
		privateSearchClient, err := web.NewClient(
			web.WithProxyConfig(web.ProxyConfig{
				HTTPProxy:  fx.proxySrv.URL,
				HTTPSProxy: fx.proxySrv.URL,
			}),
			web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}),
			web.WithSearchConfig(web.SearchConfig{
				Provider: web.SearchProviderSearXNG,
				Endpoint: ep,
			}),
		)
		if err != nil {
			t.Fatalf("NewClient(private trusted search %s): %v", ep, err)
		}
		res, err := privateSearchClient.Search(ctx, web.SearchRequest{Query: "tailscale"})
		_ = privateSearchClient.Close(ctx)
		if err != nil || len(res.Hits) != 1 || searxHits.Load() != beforeHits+1 {
			t.Fatalf("trusted private search %s = (%+v, %v), hits=%d", ep, res, err, searxHits.Load())
		}
		if connects, https := fx.counts(); len(connects) != 0 || len(https) != 0 {
			t.Fatalf("trusted private search %s must bypass proxy, got connects=%v http=%v", ep, connects, https)
		}
	}
	fx.resetCounts()

	// 2) Requests matching NO_PROXY go direct and enforce full dial-time DNS rebinding protection.
	for _, u := range []string{"http://direct.example/a", "http://sub.bypass.example/b"} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: u}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("NO_PROXY target %s err = %v, want ErrBlockedHost", u, err)
		}
	}
	if connects, https := fx.counts(); len(connects) != 0 || len(https) != 0 {
		t.Fatalf("NO_PROXY requests should not hit proxy, got connects=%v http=%v", connects, https)
	}

	// 3) Redirect from a proxied host to a NO_PROXY host clears proxy dial trust on Hop 2 and enforces
	// dial-time DNS rebinding checks on the direct target.
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://public.example/redir-to-noproxy"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("proxied -> NO_PROXY DNS rebinding redirect err = %v, want ErrBlockedHost", err)
	}

	// 4) Non-matching suffix (notdirect.example) must NOT match direct.example and still routes via proxy.
	resNotBypassed, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://notdirect.example/ok"})
	if err != nil || !strings.Contains(resNotBypassed.Content, "proxied ok") {
		t.Fatalf("non-matching suffix notdirect.example = (%+v, %v), want proxied ok", resNotBypassed, err)
	}

	// 5) Wildcard NO_PROXY="*" forces direct connection and dial-time SSRF checking for every host.
	wildcardClient, err := web.NewClient(
		web.WithProxyConfig(web.ProxyConfig{
			HTTPProxy: fx.proxySrv.URL,
			NoProxy:   "*",
		}),
		web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.8")}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(wildcard no_proxy): %v", err)
	}
	if _, err := wildcardClient.ReadPage(ctx, web.ReadPageRequest{URL: "http://anything.example/test"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("NO_PROXY=* target err = %v, want ErrBlockedHost", err)
	}

	// 6) HTTPS-only proxy configured via hostname cannot be abused to directly reach http://proxy-host:port
	// when that hostname resolves to a private IP (direct HTTP requests have no active proxy dial trust).
	httpsOnlyClient, err := web.NewClient(
		web.WithProxyConfig(web.ProxyConfig{
			HTTPSProxy: "http://proxy.corp.example:8080",
		}),
		web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(https-only proxy): %v", err)
	}
	if _, err := httpsOnlyClient.ReadPage(ctx, web.ReadPageRequest{URL: "http://proxy.corp.example:8080/admin"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("direct HTTP to HTTPS-only proxy host err = %v, want ErrBlockedHost", err)
	}
}

func TestClient_DirectFakeIPBlockedWithActionableGuidance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	client, err := web.NewClient(
		web.WithProxyConfig(web.ProxyConfig{Direct: true}),
		web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("198.18.0.128")}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(direct fake-ip): %v", err)
	}
	t.Cleanup(func() { _ = client.Close(ctx) })

	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{
			name: "default_search_fake_ip",
			run: func() error {
				_, err := client.Search(ctx, web.SearchRequest{Query: "eri agent"})
				return err
			},
		},
		{
			name: "read_page_fake_ip",
			run: func() error {
				_, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "https://example.com/guide"})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.run()
			if !errors.Is(err, web.ErrBlockedHost) {
				t.Fatalf("%s err = %v, want ErrBlockedHost", tc.name, err)
			}
			msg := err.Error()
			for _, want := range []string{"198.18.0.128", "198.18.0.0/15", web.EnvProxy, web.EnvAllowCIDRs, "HTTPS_PROXY", "fake-ip-filter", "redir-host"} {
				if !strings.Contains(msg, want) {
					t.Errorf("%s error message missing guidance %q: %s", tc.name, want, msg)
				}
			}
		})
	}

	// Direct IP literal in 198.18.0.0/15 is still blocked at URL validation before DNS lookup.
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://198.18.0.1/"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("ReadPage(198.18.0.1 literal) err = %v, want ErrBlockedHost", err)
	}
}

func TestClient_ProcessEnvProxyPrecedenceAndDirectOverride(t *testing.T) {
	// Not parallel: mutates process environment via t.Setenv.
	ctx := context.Background()

	fx := newLocalProxyFixture(t, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<html><head><title>Env Proxy OK</title></head><body><p>Reached via env proxy.</p></body></html>`)
	}))

	clearProxyEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			web.EnvProxy, web.EnvNoProxy, web.EnvAllowCIDRs,
			"HTTP_PROXY", "http_proxy",
			"HTTPS_PROXY", "https_proxy",
			"ALL_PROXY", "all_proxy",
			"NO_PROXY", "no_proxy",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("zero_option_client_honors_http_and_https_proxy_env", func(t *testing.T) {
		clearProxyEnv(t)
		t.Setenv("HTTP_PROXY", fx.proxySrv.URL)
		t.Setenv("HTTPS_PROXY", fx.proxySrv.URL)
		fx.resetCounts()

		client, err := web.NewClient()
		if err != nil {
			t.Fatalf("NewClient(): %v", err)
		}
		t.Cleanup(func() { _ = client.Close(ctx) })

		res, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://public.example/env-http"})
		if err != nil {
			t.Fatalf("ReadPage via HTTP_PROXY err = %v", err)
		}
		if res.Title != "Env Proxy OK" || !strings.Contains(res.Content, "Reached via env proxy.") {
			t.Fatalf("ReadPage via HTTP_PROXY res = %+v", res)
		}

		// Default HTTPS auto search must attempt CONNECT mcp.exa.ai:443 first, then fall back to html.duckduckgo.com:443 through HTTPS_PROXY.
		_, _ = client.Search(ctx, web.SearchRequest{Query: "eri"})
		connects, https := fx.counts()
		if len(https) != 1 || len(connects) != 2 || connects[0] != "mcp.exa.ai:443" || connects[1] != "html.duckduckgo.com:443" {
			t.Fatalf("unexpected proxy traffic: connects=%v http=%v", connects, https)
		}
	})

	t.Run("eri_web_proxy_overrides_broken_standard_proxy", func(t *testing.T) {
		clearProxyEnv(t)
		deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		deadURL := deadSrv.URL
		deadSrv.Close()

		t.Setenv("HTTP_PROXY", deadURL)
		t.Setenv(web.EnvProxy, fx.proxySrv.URL)

		client, err := web.NewClient()
		if err != nil {
			t.Fatalf("NewClient(): %v", err)
		}
		t.Cleanup(func() { _ = client.Close(ctx) })

		res, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://public.example/override"})
		if err != nil || res.Title != "Env Proxy OK" {
			t.Fatalf("ReadPage via ERI_WEB_PROXY override = (%+v, %v)", res, err)
		}
	})

	t.Run("eri_web_proxy_direct_ignores_standard_and_system_proxy", func(t *testing.T) {
		clearProxyEnv(t)
		t.Setenv("HTTP_PROXY", fx.proxySrv.URL)
		t.Setenv("HTTPS_PROXY", fx.proxySrv.URL)
		t.Setenv(web.EnvProxy, "direct")

		got := web.ProxyConfigFromEnv()
		if !got.Direct || got.HTTPProxy != "" || got.HTTPSProxy != "" {
			t.Fatalf("ProxyConfigFromEnv() = %+v, want Direct=true", got)
		}
		gotSys := web.ProxyConfigFromEnvOrSystem()
		if !gotSys.Direct || gotSys.HTTPProxy != "" || gotSys.HTTPSProxy != "" {
			t.Fatalf("ProxyConfigFromEnvOrSystem() = %+v, want Direct=true", gotSys)
		}
	})
}

func TestClient_AllowedCIDRsSupportsFakeIPAndPreservesOtherSSRFGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1) Invalid CIDR / IP entries fail construction cleanly with ErrInvalidConfig.
	for _, bad := range [][]string{
		{""},
		{"not-a-cidr"},
		{"198.18.0.0/99"},
	} {
		if _, err := web.NewClient(web.WithAllowedCIDRs(bad...)); !errors.Is(err, web.ErrInvalidConfig) {
			t.Fatalf("NewClient(WithAllowedCIDRs(%v)) err = %v, want ErrInvalidConfig", bad, err)
		}
	}

	// 2) AllowedCIDRsFromEnvWithLookup parses comma-separated entries cleanly.
	parsed := web.AllowedCIDRsFromEnvWithLookup(func(k string) string {
		if k == web.EnvAllowCIDRs {
			return " 198.18.0.0/15 , 10.20.30.40 "
		}
		return ""
	})
	if len(parsed) != 2 || parsed[0] != "198.18.0.0/15" || parsed[1] != "10.20.30.40" {
		t.Fatalf("AllowedCIDRsFromEnvWithLookup() = %v", parsed)
	}

	// 3) Allowing a specific loopback IP (127.0.0.1/32) via WithAllowedCIDRs lets a local httptest
	// server be reached directly while still blocking localhost, *.local, RFC1918, metadata,
	// 198.18.0.0/15, and redirects to non-exempt private IPs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><head><title>CIDR Allowed</title></head><body><p>Reached via allowed CIDR.</p></body></html>`)
		case "/redir-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/redir-fakeip":
			http.Redirect(w, r, "http://198.18.0.1:9090/configs", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	cidrClient, err := web.NewClient(
		web.WithProxyConfig(web.ProxyConfig{Direct: true}),
		web.WithAllowedCIDRs("127.0.0.1/32", "198.18.0.0/15"),
		web.WithLookupIP(func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "fakeip-public.example":
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			case "metadata-rebind.example":
				return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
			default:
				return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(WithAllowedCIDRs): %v", err)
	}
	t.Cleanup(func() { _ = cidrClient.Close(ctx) })

	// Direct IP literal and DNS-resolved host inside the allowed CIDR succeed.
	res, err := cidrClient.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/ok"})
	if err != nil || res.Title != "CIDR Allowed" {
		t.Fatalf("ReadPage(allowed CIDR) = (%+v, %v)", res, err)
	}
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	resDNS, err := cidrClient.ReadPage(ctx, web.ReadPageRequest{URL: "http://fakeip-public.example:" + port + "/ok"})
	if err != nil || resDNS.Title != "CIDR Allowed" {
		t.Fatalf("ReadPage(DNS -> allowed CIDR) = (%+v, %v)", resDNS, err)
	}

	// Non-exempt private/link-local targets, localhost/.local/.internal hostnames, DNS rebinding to
	// metadata IP, and redirects to metadata IP all remain strictly blocked.
	for _, blocked := range []string{
		"http://localhost:" + port + "/ok",
		"http://service.local/health",
		"http://metadata.internal/latest",
		"http://10.0.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata-rebind.example/test",
		srv.URL + "/redir-metadata",
		srv.URL + "/redir-fakeip",
		"http://198.18.0.1:9090/configs",
		"http://[::ffff:198.18.0.1]:9090/configs",
	} {
		if _, err := cidrClient.ReadPage(ctx, web.ReadPageRequest{URL: blocked}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("ReadPage(%q) with limited CIDR allowlist err = %v, want ErrBlockedHost", blocked, err)
		}
	}

	// Verify 198.18.0.0/15 exemption unblocks DNS-resolved public hostnames (Fake-IP pool)
	// while still blocking bare 198.18.x.y IP literals and 302 redirects to bare Fake-IPs
	// before any DNS lookup or dial attempt occurs.
	var fakeIPLookupCalls atomic.Int32
	fakeIPOnlyClient, err := web.NewClient(
		web.WithProxyConfig(web.ProxyConfig{Direct: true}),
		web.WithAllowedCIDRs("198.18.0.0/15"),
		web.WithRequestTimeout(150*time.Millisecond),
		web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
			fakeIPLookupCalls.Add(1)
			return []netip.Addr{netip.MustParseAddr("198.18.0.128")}, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(198.18.0.0/15): %v", err)
	}
	t.Cleanup(func() { _ = fakeIPOnlyClient.Close(ctx) })

	for _, bareFakeIP := range []string{
		"http://198.18.0.1:9090/configs",
		"http://198.18.0.128/",
		"http://[::ffff:198.18.0.1]:9090/configs",
	} {
		if _, err := fakeIPOnlyClient.ReadPage(ctx, web.ReadPageRequest{URL: bareFakeIP}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("bare Fake-IP literal %q with 198.18.0.0/15 allowlist err = %v, want ErrBlockedHost", bareFakeIP, err)
		}
	}
	if fakeIPLookupCalls.Load() != 0 {
		t.Fatalf("bare Fake-IP literals should be rejected before lookup/dial, got %d lookup calls", fakeIPLookupCalls.Load())
	}

	if _, err := fakeIPOnlyClient.ReadPage(ctx, web.ReadPageRequest{URL: "http://fakeip-exempt.example/"}); errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("198.18.0.128 via hostname DNS should be exempt from ErrBlockedHost when 198.18.0.0/15 is allowed, got %v", err)
	}
	if fakeIPLookupCalls.Load() == 0 {
		t.Fatalf("expected DNS lookup to run for public hostname fakeip-exempt.example")
	}
}

func TestClient_ConcurrentProxyAndSSRFRequests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	fx := newLocalProxyFixture(t, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/doc-"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, "<html><head><title>Doc %s</title></head><body><p>Body %s</p></body></html>", r.URL.Path, r.URL.Path)
		case r.URL.Path == "/redir-private":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case r.URL.Path == "/search":
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query().Get("q")
			_, _ = fmt.Fprintf(w, `{"results":[{"title":"Hit %s","url":"https://docs.example.com/%s"}]}`, q, q)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	client, err := web.NewClient(
		web.WithProxyConfig(web.ProxyConfig{
			HTTPProxy:  fx.proxySrv.URL,
			HTTPSProxy: fx.proxySrv.URL,
			NoProxy:    "bypass.example",
		}),
		web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderJSON,
			Endpoint: "http://search.example/search",
		}),
	)
	if err != nil {
		t.Fatalf("NewClient(concurrent proxy): %v", err)
	}
	t.Cleanup(func() { _ = client.Close(ctx) })

	const workers = 20
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 5 {
			case 0:
				path := fmt.Sprintf("/doc-%d", idx)
				res, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://docs.example.com" + path})
				if err != nil || !strings.Contains(res.Content, "Body "+path) {
					errCh <- fmt.Errorf("worker %d proxied ReadPage = (%+v, %w)", idx, res, err)
				}
			case 1:
				q := fmt.Sprintf("q-%d", idx)
				res, err := client.Search(ctx, web.SearchRequest{Query: q})
				if err != nil || len(res.Hits) != 1 || res.Hits[0].Title != "Hit "+q {
					errCh <- fmt.Errorf("worker %d proxied Search = (%+v, %w)", idx, res, err)
				}
			case 2:
				if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://169.254.169.254/latest/meta-data/"}); !errors.Is(err, web.ErrBlockedHost) {
					errCh <- fmt.Errorf("worker %d blocked IP literal err = %w", idx, err)
				}
			case 3:
				if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://docs.example.com/redir-private"}); !errors.Is(err, web.ErrBlockedHost) {
					errCh <- fmt.Errorf("worker %d redirect to private err = %w", idx, err)
				}
			case 4:
				if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: "http://bypass.example/rebind"}); !errors.Is(err, web.ErrBlockedHost) {
					errCh <- fmt.Errorf("worker %d NO_PROXY rebind err = %w", idx, err)
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
