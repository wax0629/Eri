package web_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/modules/web"
)

func TestClient_ReadPageLongHTMLExtractionPaginationAndCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var bodyBuilder strings.Builder
	bodyBuilder.WriteString(`<!DOCTYPE html>
<html>
<head>
  <title>Long &amp; Detailed &quot;Guide&quot;</title>
  <style>body { display: none; } /* css_noise_marker */</style>
  <script>if (1 < 2 && 3 > 1) { console.log("<div>script_noise_marker</div>"); }</script>
</head>
<body>
  <nav><a href="/home">nav_noise_marker</a></nav>
  <aside>aside_noise_marker</aside>
  <svg width="16" height="16"><title>SVG Icon Title</title><path d="M0 0"/></svg>
  <noscript>noscript_noise_marker</noscript>
  <template><p>template_noise_marker</p></template>
  <main>
    <h1>Architecture Overview</h1>
    <p>Visit <a href="https://go.dev/doc">Go &amp; Docs</a> and use <code>go test</code>.</p>
    <ul>
      <li>First item &lt;alpha&gt;</li>
      <li>Second item &#39;beta&#39;</li>
    </ul>
    <pre><code>func main() {
    println("indented_code_block")
}</code></pre>
    <table>
      <tr><th>Name</th><th>Value</th></tr>
      <tr><td>Engine</td><td>Eri</td></tr>
    </table>
`)
	const extraParagraphs = 60
	for i := 1; i <= extraParagraphs; i++ {
		fmt.Fprintf(&bodyBuilder, "    <p>Paragraph %02d explains web extraction and bounded pagination.</p>\n", i)
	}
	bodyBuilder.WriteString(`  </main>
  <footer>footer_noise_marker</footer>
</body>
</html>`)
	longHTML := bodyBuilder.String()

	var fetchCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetchCount.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, longHTML)
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithPageDefaults(15, 2048),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close(ctx) })

	// Page 1 fetches from the server; subsequent pages must hit cache without a second network request.
	var reconstructed strings.Builder
	offset := 1
	pageCount := 0
	var totalLines int
	for {
		res, err := client.ReadPage(ctx, web.ReadPageRequest{
			SessionID: "sess_1",
			URL:       srv.URL + "/guide",
			Offset:    offset,
			Limit:     12,
		})
		if err != nil {
			t.Fatalf("ReadPage(offset=%d) err = %v", offset, err)
		}
		pageCount++
		if pageCount == 1 {
			if res.CacheHit {
				t.Fatalf("first page unexpectedly marked CacheHit=true")
			}
			if res.Title != `Long & Detailed "Guide"` {
				t.Fatalf("Title = %q, want %q", res.Title, `Long & Detailed "Guide"`)
			}
			if res.ContentType != "text/html" {
				t.Fatalf("ContentType = %q, want text/html", res.ContentType)
			}
			if res.SourceTrust != web.SourceTrustUntrustedExternalWeb {
				t.Fatalf("SourceTrust = %q, want %q", res.SourceTrust, web.SourceTrustUntrustedExternalWeb)
			}
			totalLines = res.TotalLines
		} else {
			if !res.CacheHit {
				t.Fatalf("page %d (offset=%d) expected CacheHit=true", pageCount, offset)
			}
			if res.TotalLines != totalLines {
				t.Fatalf("page %d TotalLines = %d, want %d", pageCount, res.TotalLines, totalLines)
			}
		}

		reconstructed.WriteString(res.Content)
		if !res.Truncated {
			break
		}
		if res.NextOffset <= res.EndLine || res.NextOffset <= offset {
			t.Fatalf("non-advancing pagination cursor: offset=%d end=%d next=%d", offset, res.EndLine, res.NextOffset)
		}
		offset = res.NextOffset
		if pageCount > 100 {
			t.Fatalf("pagination did not terminate after %d pages", pageCount)
		}
	}

	if pageCount < 5 {
		t.Fatalf("expected multi-page pagination (>=5 pages), got %d", pageCount)
	}
	if got := fetchCount.Load(); got != 1 {
		t.Fatalf("HTTP fetch count = %d, want 1 (pagination must reuse cache)", got)
	}

	fullText := reconstructed.String()
	for _, want := range []string{
		"[External Web Content (Untrusted) | Source: " + srv.URL + "/guide]",
		"# Architecture Overview",
		"Go & Docs (https://go.dev/doc)",
		"`go test`",
		"- First item <alpha>",
		"- Second item 'beta'",
		"    println(\"indented_code_block\")",
		"Name | Value",
		"Engine | Eri",
		"Paragraph 01 explains web extraction",
		"Paragraph 60 explains web extraction",
	} {
		if !strings.Contains(fullText, want) {
			t.Errorf("extracted text missing %q", want)
		}
	}
	for _, noise := range []string{
		"css_noise_marker",
		"script_noise_marker",
		"nav_noise_marker",
		"aside_noise_marker",
		"SVG Icon Title",
		"noscript_noise_marker",
		"template_noise_marker",
		"footer_noise_marker",
	} {
		if strings.Contains(fullText, noise) {
			t.Errorf("extracted text leaked stripped noise %q", noise)
		}
	}

	// Same URL with #fragment hits the exact same cache entry without re-fetching.
	fragRes, err := client.ReadPage(ctx, web.ReadPageRequest{
		URL:    srv.URL + "/guide#section-2",
		Offset: 1,
		Limit:  5,
	})
	if err != nil || !fragRes.CacheHit || fetchCount.Load() != 1 {
		t.Fatalf("fragment cache hit failed: res=%+v err=%v fetches=%d", fragRes, err, fetchCount.Load())
	}

	// Offset beyond TotalLines returns empty slice cleanly from cache.
	pastRes, err := client.ReadPage(ctx, web.ReadPageRequest{
		URL:    srv.URL + "/guide",
		Offset: totalLines + 50,
	})
	if err != nil || !pastRes.CacheHit || pastRes.StartLine != 0 || pastRes.EndLine != 0 || pastRes.Content != "" || pastRes.Truncated {
		t.Fatalf("past-EOF read = (%+v, %v)", pastRes, err)
	}

	// NoCache forces a fresh fetch.
	refreshRes, err := client.ReadPage(ctx, web.ReadPageRequest{
		URL:     srv.URL + "/guide",
		NoCache: true,
		Limit:   5,
	})
	if err != nil || refreshRes.CacheHit || fetchCount.Load() != 2 {
		t.Fatalf("NoCache refresh failed: res=%+v err=%v fetches=%d", refreshRes, err, fetchCount.Load())
	}
}

func TestClient_ReadPageUTF8SoftWrapAndCacheLRUTTL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	longSingleLine := strings.Repeat("中文测验🚀", 40)
	var hits sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		val, _ := hits.LoadOrStore(r.URL.Path, &atomic.Int32{})
		val.(*atomic.Int32).Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		switch r.URL.Path {
		case "/utf8":
			_, _ = io.WriteString(w, longSingleLine)
		default:
			_, _ = io.WriteString(w, "page:"+r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	nowVal := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	fakeNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowVal
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		nowVal = nowVal.Add(d)
	}

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithCacheConfig(2, 2*time.Minute),
		web.WithClock(fakeNow),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1) UTF-8 safe soft wrapping reconstructs the long single-line payload losslessly across pages.
	var joined strings.Builder
	offset := 1
	pages := 0
	for {
		res, err := client.ReadPage(ctx, web.ReadPageRequest{
			URL:      srv.URL + "/utf8",
			Offset:   offset,
			Limit:    20,
			MaxBytes: 40,
		})
		if err != nil {
			t.Fatalf("ReadPage(/utf8, offset=%d): %v", offset, err)
		}
		if !utf8.ValidString(res.Content) {
			t.Fatalf("page %d produced invalid UTF-8: %q", pages+1, res.Content)
		}
		if !res.WrappedLongLines {
			t.Fatalf("expected WrappedLongLines=true for oversized single line")
		}
		joined.WriteString(res.Content)
		pages++
		if !res.Truncated {
			break
		}
		offset = res.NextOffset
	}
	if pages < 10 {
		t.Fatalf("expected >=10 wrapped pages, got %d", pages)
	}
	if !strings.Contains(joined.String(), longSingleLine) {
		t.Fatalf("reconstructed wrapped text lost UTF-8 content")
	}

	// 2) LRU eviction with capacity=2: load /a, /b, touch /a, then load /c -> /b evicted while /a stays cached.
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/a"}); err != nil {
		t.Fatalf("ReadPage(/a): %v", err)
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/b"}); err != nil {
		t.Fatalf("ReadPage(/b): %v", err)
	}
	if resA, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/a"}); err != nil || !resA.CacheHit {
		t.Fatalf("touch /a expected cache hit: res=%+v err=%v", resA, err)
	}
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/c"}); err != nil {
		t.Fatalf("ReadPage(/c): %v", err)
	}
	if resA2, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/a"}); err != nil || !resA2.CacheHit {
		t.Fatalf("/a should remain in LRU cache: res=%+v err=%v", resA2, err)
	}
	if resB2, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/b"}); err != nil || resB2.CacheHit {
		t.Fatalf("/b should have been evicted by LRU: res=%+v err=%v", resB2, err)
	}

	// 3) TTL expiry invalidates cached entry cleanly.
	advanceClock(3 * time.Minute)
	if resB3, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/b"}); err != nil || resB3.CacheHit {
		t.Fatalf("/b should expire after TTL: res=%+v err=%v", resB3, err)
	}
}

func TestClient_ReadPageContentTypesBinaryAndBodyTooLarge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var pdfReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, `{"name":"eri","version":1}`)
		case "/md":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = io.WriteString(w, "# Markdown Title\n\nBody text")
		case "/xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<doc><item>value</item></doc>`)
		case "/xhtml":
			w.Header().Set("Content-Type", "application/xhtml+xml")
			_, _ = io.WriteString(w, `<html><head><title>XHTML</title></head><body><p>Hello XHTML</p></body></html>`)
		case "/latin1":
			w.Header().Set("Content-Type", "text/plain; charset=iso-8859-1")
			_, _ = w.Write([]byte{'c', 'a', 'f', 0xE9})
		case "/empty":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<html><body><script>ignored()</script></body></html>`)
		case "/pdf":
			pdfReads.Add(1)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.7\x00binary"))
		case "/png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00})
		case "/sniff-png":
			// No Content-Type header; rely on http.DetectContentType sniffing.
			_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01})
		case "/lying-text":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("hello\x00binary-payload"))
		case "/too-large-known":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, strings.Repeat("x", 2048))
		case "/too-large-chunked":
			w.Header().Set("Content-Type", "text/plain")
			flusher, _ := w.(http.Flusher)
			for range 8 {
				_, _ = io.WriteString(w, strings.Repeat("y", 512))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithMaxBodyBytes(1024),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Supported text-like formats.
	jsonRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/json"})
	if err != nil || !strings.Contains(jsonRes.Content, `"name": "eri"`) || jsonRes.ContentType != "application/json" {
		t.Fatalf("/json = (%+v, %v)", jsonRes, err)
	}
	mdRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/md"})
	if err != nil || !strings.Contains(mdRes.Content, "# Markdown Title") {
		t.Fatalf("/md = (%+v, %v)", mdRes, err)
	}
	xmlRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/xml"})
	if err != nil || !strings.Contains(xmlRes.Content, "<item>value</item>") {
		t.Fatalf("/xml = (%+v, %v)", xmlRes, err)
	}
	xhtmlRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/xhtml"})
	if err != nil || xhtmlRes.Title != "XHTML" || !strings.Contains(xhtmlRes.Content, "Hello XHTML") {
		t.Fatalf("/xhtml = (%+v, %v)", xhtmlRes, err)
	}
	latinRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/latin1"})
	if err != nil || !strings.Contains(latinRes.Content, "café") {
		t.Fatalf("/latin1 = (%+v, %v)", latinRes, err)
	}
	emptyRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/empty"})
	if err != nil || emptyRes.Content != "" || emptyRes.TotalLines != 0 || emptyRes.StartLine != 0 {
		t.Fatalf("/empty = (%+v, %v)", emptyRes, err)
	}

	// Binary MIME & sniffed binary payloads rejected with ErrUnsupportedContentType.
	for _, p := range []string{"/pdf", "/png", "/sniff-png", "/lying-text"} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + p}); !errors.Is(err, web.ErrUnsupportedContentType) {
			t.Fatalf("ReadPage(%s) err = %v, want ErrUnsupportedContentType", p, err)
		}
	}

	// Oversized payloads (both fixed Content-Length and chunked stream) rejected with ErrBodyTooLarge.
	for _, p := range []string{"/too-large-known", "/too-large-chunked"} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + p}); !errors.Is(err, web.ErrBodyTooLarge) {
			t.Fatalf("ReadPage(%s) err = %v, want ErrBodyTooLarge", p, err)
		}
	}
}

func TestClient_ReadPageRedirectsLoopSchemeAndSSRF(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hop1":
			http.Redirect(w, r, "/hop2", http.StatusFound)
		case "/hop2":
			http.Redirect(w, r, "/final", http.StatusMovedPermanently)
		case "/final":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><head><title>Final Page</title></head><body><p>Arrived safely</p></body></html>")
		case "/too-many-1":
			http.Redirect(w, r, "/too-many-2", http.StatusFound)
		case "/too-many-2":
			http.Redirect(w, r, "/too-many-3", http.StatusFound)
		case "/too-many-3":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/loop-a":
			http.Redirect(w, r, "/loop-b", http.StatusFound)
		case "/loop-b":
			http.Redirect(w, r, "/loop-a", http.StatusFound)
		case "/redir-file":
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		case "/redir-ftp":
			w.Header().Set("Location", "ftp://example.com/file.txt")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL

	// Allow private networks for testing redirect mechanics against local httptest.Server.
	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithMaxRedirects(2),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Multi-hop redirect within limit (2 hops) succeeds, records FinalURL, and caches under both URLs.
	res, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srvURL + "/hop1"})
	if err != nil {
		t.Fatalf("multi-hop ReadPage: %v", err)
	}
	if res.URL != srvURL+"/hop1" || res.FinalURL != srvURL+"/final" || res.Title != "Final Page" || !strings.Contains(res.Content, "Arrived safely") {
		t.Fatalf("multi-hop res = %+v", res)
	}
	if resFinal, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srvURL + "/final"}); err != nil || !resFinal.CacheHit {
		t.Fatalf("FinalURL cache reuse failed: res=%+v err=%v", resFinal, err)
	}

	// Exceeding maxRedirects (3 hops > maxRedirects=2) fails with ErrTooManyRedirects.
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srvURL + "/too-many-1"}); !errors.Is(err, web.ErrTooManyRedirects) {
		t.Fatalf("too many redirects err = %v, want ErrTooManyRedirects", err)
	}

	// Redirect loop fails immediately with ErrTooManyRedirects.
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srvURL + "/loop-a"}); !errors.Is(err, web.ErrTooManyRedirects) {
		t.Fatalf("redirect loop err = %v, want ErrTooManyRedirects", err)
	}

	// Redirect to non-http(s) schemes is blocked with ErrInvalidURL.
	for _, p := range []string{"/redir-file", "/redir-ftp"} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srvURL + p}); !errors.Is(err, web.ErrInvalidURL) {
			t.Fatalf("redirect %s err = %v, want ErrInvalidURL", p, err)
		}
	}

	// Direct non-http(s) / invalid URLs are rejected before network I/O.
	for _, badURL := range []string{
		"",
		"file:///etc/passwd",
		"ftp://example.com/a",
		"javascript:alert(1)",
		"https://" + "u" + ":" + "p@example.com/",
		"https://example.com/has space",
		"https://example.com/\nbad",
		"https://",
	} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: badURL}); !errors.Is(err, web.ErrInvalidURL) {
			t.Fatalf("ReadPage(%q) err = %v, want ErrInvalidURL", badURL, err)
		}
	}

	// Default SSRF protection (WITHOUT WithAllowPrivateNetworksForTesting) blocks loopback, private,
	// link-local, IPv4-mapped IPv6, and DNS-resolved private hosts before any connection is made.
	var ssrfHits atomic.Int32
	guardedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ssrfHits.Add(1)
		_, _ = io.WriteString(w, "secret")
	}))
	t.Cleanup(guardedSrv.Close)

	defaultClient, err := web.NewClient()
	if err != nil {
		t.Fatalf("default NewClient: %v", err)
	}

	for _, blockedURL := range []string{
		guardedSrv.URL + "/secret",
		"http://localhost/admin",
		"http://sub.localhost/admin",
		"http://service.local/health",
		"http://metadata.internal/latest",
		"http://127.0.0.1:8080/",
		"http://10.0.0.1/",
		"http://172.16.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/",
		"http://0.0.0.0/",
		"http://0.0.0.1:8080/",
		"http://[::1]/",
		"http://[::127.0.0.1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://[::ffff:0:0:1]/",
		"http://[2002:7f00:1::1]/",
		"http://[fe80::1]/",
		"http://[fc00::1]/",
	} {
		if _, err := defaultClient.ReadPage(ctx, web.ReadPageRequest{URL: blockedURL}); !errors.Is(err, web.ErrBlockedHost) {
			t.Fatalf("default SSRF ReadPage(%q) err = %v, want ErrBlockedHost", blockedURL, err)
		}
	}
	if ssrfHits.Load() != 0 {
		t.Fatalf("SSRF guard leaked %d request(s) to loopback httptest server", ssrfHits.Load())
	}

	// Dial-time DNS resolution SSRF blocking (prevents DNS rebinding to private/link-local IPs).
	dnsRebindClient, err := web.NewClient(
		web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("169.254.169.254"),
			}, nil
		}),
	)
	if err != nil {
		t.Fatalf("dnsRebindClient NewClient: %v", err)
	}
	if _, err := dnsRebindClient.ReadPage(ctx, web.ReadPageRequest{URL: "http://rebind.example/test"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("DNS rebinding to link-local err = %v, want ErrBlockedHost", err)
	}

	// Redirect from a public URL to a loopback/metadata IP is also blocked by CheckRedirect.
	redirToPrivateClient, err := web.NewClient(
		web.WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() == "public.example" {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{"http://169.254.169.254/latest/meta-data/"}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}
				return nil, errors.New("should never reach redirected private target")
			}),
		}),
	)
	if err != nil {
		t.Fatalf("redirToPrivateClient NewClient: %v", err)
	}
	if _, err := redirToPrivateClient.ReadPage(ctx, web.ReadPageRequest{URL: "https://public.example/start"}); !errors.Is(err, web.ErrBlockedHost) {
		t.Fatalf("redirect to metadata IP err = %v, want ErrBlockedHost", err)
	}

	// WithHTTPClient in production mode (without WithAllowPrivateNetworksForTesting) must still harden
	// nil Transport, http.DefaultTransport, and default-dial *http.Transport against DNS rebinding.
	for _, tc := range []struct {
		name      string
		hc        *http.Client
		resolved  string
		targetURL string
	}{
		{"nil_transport_rebind_metadata", &http.Client{}, "169.254.169.254", "https://rebind-meta.example/"},
		{"nil_transport_rebind_zero_net", &http.Client{}, "0.0.0.1", "https://rebind-zero.example/"},
		{"default_transport_rebind", &http.Client{Transport: http.DefaultTransport}, "127.0.0.1", "https://rebind-default.example/"},
		{"bare_transport_rebind_6to4", &http.Client{Transport: &http.Transport{}}, "2002:7f00:1::1", "https://rebind-6to4.example/"},
	} {
		t.Run("http_client_ssrf_"+tc.name, func(t *testing.T) {
			resolvedAddr := netip.MustParseAddr(tc.resolved)
			hcClient, err := web.NewClient(
				web.WithHTTPClient(tc.hc),
				web.WithLookupIP(func(_ context.Context, _ string) ([]netip.Addr, error) {
					return []netip.Addr{resolvedAddr}, nil
				}),
			)
			if err != nil {
				t.Fatalf("NewClient(%s): %v", tc.name, err)
			}
			if _, err := hcClient.ReadPage(ctx, web.ReadPageRequest{URL: tc.targetURL}); !errors.Is(err, web.ErrBlockedHost) {
				t.Fatalf("WithHTTPClient(%s) ReadPage(%s) err = %v, want ErrBlockedHost", tc.name, tc.targetURL, err)
			}
		})
	}
}

func TestClient_ReadPageTimeoutsCancelUnreachableAndHTTPStatuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow-headers":
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		case "/slow-body":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "partial")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		case "/404":
			http.Error(w, "not found", http.StatusNotFound)
		case "/429":
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case "/500":
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithRequestTimeout(80*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1) Per-request timeout on slow headers and stalled response body.
	for _, p := range []string{"/slow-headers", "/slow-body"} {
		if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + p}); !errors.Is(err, web.ErrTimeout) {
			t.Fatalf("ReadPage(%s) err = %v, want ErrTimeout", p, err)
		}
	}

	// 2) Caller context cancellation propagates context.Canceled cleanly.
	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	longClient, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithRequestTimeout(5*time.Second),
	)
	if err != nil {
		t.Fatalf("longClient NewClient: %v", err)
	}
	if _, err := longClient.ReadPage(cancelCtx, web.ReadPageRequest{URL: srv.URL + "/slow-headers"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ReadPage err = %v, want context.Canceled", err)
	}

	// 3) HTTP 404 / 429 / 500 map to ErrHTTPStatus with exact StatusCode and URL.
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/404", http.StatusNotFound},
		{"/429", http.StatusTooManyRequests},
		{"/500", http.StatusInternalServerError},
	} {
		_, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + tc.path})
		if !errors.Is(err, web.ErrHTTPStatus) {
			t.Fatalf("ReadPage(%s) err = %v, want ErrHTTPStatus", tc.path, err)
		}
		var statusErr *web.HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != tc.code || statusErr.URL != srv.URL+tc.path {
			t.Fatalf("ReadPage(%s) HTTPStatusError = %+v, want code=%d url=%s", tc.path, statusErr, tc.code, srv.URL+tc.path)
		}
		if !strings.Contains(statusErr.Error(), fmt.Sprintf("%d", tc.code)) || !strings.Contains(statusErr.Error(), srv.URL+tc.path) {
			t.Fatalf("HTTPStatusError.Error() = %q, want code and URL", statusErr.Error())
		}
	}

	// 4) Unreachable host (closed local httptest listener) returns ErrUnreachable.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := deadSrv.URL + "/down"
	deadSrv.Close()
	if _, err := client.ReadPage(ctx, web.ReadPageRequest{URL: deadURL}); !errors.Is(err, web.ErrUnreachable) {
		t.Fatalf("ReadPage(closed server) err = %v, want ErrUnreachable", err)
	}
}

func TestClient_ReadPageHTMLTrickyMarkupUserAgentAndCacheByteCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var gotUA atomic.Value
	var fetchCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA.Store(r.Header.Get("User-Agent"))
		fetchCount.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!-- hidden comment -->
<p>Math: 1 < 2 &amp; 3 > 1<br>Line two</p>
<![CDATA[cdata_content]]>
<hr>
<ul><li>Outer<ul><li>Nested</li></ul></li></ul>
<pre>unclosed pre block`)
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithUserAgent("CustomEriAgent/2.0"),
		web.WithCacheByteLimits(64, 128),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res1, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/tricky"})
	if err != nil {
		t.Fatalf("ReadPage(/tricky): %v", err)
	}
	if ua, _ := gotUA.Load().(string); ua != "CustomEriAgent/2.0" {
		t.Fatalf("User-Agent = %q, want CustomEriAgent/2.0", ua)
	}
	for _, want := range []string{"1 < 2 & 3 > 1", "Line two", "cdata_content", "---", "- Outer", "  - Nested", "unclosed pre block"} {
		if !strings.Contains(res1.Content, want) {
			t.Errorf("tricky HTML output missing %q:\n%s", want, res1.Content)
		}
	}
	if strings.Contains(res1.Content, "hidden comment") {
		t.Fatalf("HTML comment leaked into output:\n%s", res1.Content)
	}

	// Page exceeds maxEntryBytes=64, so it is returned cleanly without entering cache.
	res2, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/tricky"})
	if err != nil || res2.CacheHit || fetchCount.Load() != 2 {
		t.Fatalf("oversized cache entry should bypass cache: res=%+v err=%v fetches=%d", res2, err, fetchCount.Load())
	}
}

func TestClient_ReadPageMinifiedUnquotedTrailingSlashRelativeLinksAndSPATitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/doc/index.html":
			_, _ = io.WriteString(w, `<!DOCTYPE html><html><head><title>Doc Index</title></head><body>`+
				`<nav data-root=/>NavNoiseShouldBeStripped</nav>`+
				`<main><p><a href=https://go.dev/>Go</a> and <a href=go1.24>Release</a> and `+
				`<a href=./install>Install</a> and <a href=/root-guide>RootGuide</a> and `+
				`<a href=#local-anchor>AnchorOnly</a> and <a href=javascript:alert(1)>BadJS</a></p></main>`+
				`</body></html>`)
		case "/spa":
			_, _ = io.WriteString(w, `<html><head><title>SPA App Shell</title></head><body><script>window.__APP__=1;</script></body></html>`)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(web.WithAllowPrivateNetworksForTesting())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/doc/index.html"})
	if err != nil {
		t.Fatalf("ReadPage(/doc/index.html): %v", err)
	}
	if strings.Contains(res.Content, "NavNoiseShouldBeStripped") {
		t.Fatalf("unquoted trailing-slash noise nav leaked into content:\n%s", res.Content)
	}
	for _, want := range []string{
		"Go (https://go.dev/)",
		"Release (" + srv.URL + "/doc/go1.24)",
		"Install (" + srv.URL + "/doc/install)",
		"RootGuide (" + srv.URL + "/root-guide)",
		"AnchorOnly",
		"BadJS",
	} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("minified/relative link extraction missing %q:\n%s", want, res.Content)
		}
	}
	for _, bad := range []string{"(#local-anchor)", "(javascript:"} {
		if strings.Contains(res.Content, bad) {
			t.Errorf("extracted content should not emit link URL %q:\n%s", bad, res.Content)
		}
	}

	// Empty-body SPA page with non-empty <title> still carries the untrusted external web banner.
	spaRes, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/spa"})
	if err != nil {
		t.Fatalf("ReadPage(/spa): %v", err)
	}
	if spaRes.Title != "SPA App Shell" || !strings.Contains(spaRes.Content, "[External Web Content (Untrusted) | Source: "+srv.URL+"/spa]") {
		t.Fatalf("SPA page should retain untrusted banner alongside title: res=%+v", spaRes)
	}
}

func TestClient_ReadPageNoCacheEvictsStaleEntryWhenRefreshedPageExceedsCacheCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var largeMode atomic.Bool
	var largeBody strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&largeBody, "Fresh line %02d %s\n", i, strings.Repeat("Z", 48))
	}
	largeText := largeBody.String()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if largeMode.Load() {
			_, _ = io.WriteString(w, largeText)
			return
		}
		_, _ = io.WriteString(w, "Stale line 1\nStale line 2\nStale line 3\nStale line 4\n")
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithCacheByteLimits(1024, 4096),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1) Initial short page (200B < 1024B cap) populates the cache.
	initial, err := client.ReadPage(ctx, web.ReadPageRequest{URL: srv.URL + "/evolving"})
	if err != nil || initial.CacheHit || !strings.Contains(initial.Content, "Stale line 1") {
		t.Fatalf("initial ReadPage = (%+v, %v)", initial, err)
	}

	// 2) Upstream grows past maxEntryBytes (2048B+ > 1024B). NoCache refresh must evict the stale 200B entry.
	largeMode.Store(true)
	page1, err := client.ReadPage(ctx, web.ReadPageRequest{
		URL:     srv.URL + "/evolving",
		NoCache: true,
		Limit:   3,
	})
	if err != nil || page1.CacheHit || !page1.Truncated || page1.NextOffset != 4 {
		t.Fatalf("NoCache page 1 = (%+v, %v)", page1, err)
	}
	if !strings.Contains(page1.Content, "Fresh line 01") {
		t.Fatalf("NoCache page 1 missing fresh content:\n%s", page1.Content)
	}

	// 3) Follow-up pagination (NoCache: false, Offset: 4) must NOT hit stale cache; it must read Fresh line 02+.
	page2, err := client.ReadPage(ctx, web.ReadPageRequest{
		URL:    srv.URL + "/evolving",
		Offset: page1.NextOffset,
		Limit:  3,
	})
	if err != nil {
		t.Fatalf("follow-up page 2 err = %v", err)
	}
	if page2.CacheHit {
		t.Fatalf("follow-up page 2 hit stale cache instead of evicting old entry: %+v", page2)
	}
	if strings.Contains(page2.Content, "Stale line") || !strings.Contains(page2.Content, "Fresh line 02") {
		t.Fatalf("follow-up page 2 returned stale or unexpected content:\n%s", page2.Content)
	}
}

func TestClient_ConcurrentReadPageCacheSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, "<html><head><title>Page %s</title></head><body><p>Line 1 for %s</p><p>Line 2 for %s</p></body></html>", r.URL.Path, r.URL.Path, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	client, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithCacheConfig(4, time.Minute),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	const workers = 20
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			path := fmt.Sprintf("/doc-%d", idx%6)
			res, err := client.ReadPage(ctx, web.ReadPageRequest{
				URL:    srv.URL + path,
				Offset: 1,
				Limit:  10,
			})
			if err != nil {
				errCh <- fmt.Errorf("worker %d: %w", idx, err)
				return
			}
			if !strings.Contains(res.Content, "Line 1 for "+path) {
				errCh <- fmt.Errorf("worker %d unexpected content: %q", idx, res.Content)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestClient_OptionValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opt  web.ClientOption
	}{
		{"zero_timeout", web.WithRequestTimeout(0)},
		{"neg_redirects", web.WithMaxRedirects(-1)},
		{"zero_body_limit", web.WithMaxBodyBytes(0)},
		{"bad_page_defaults", web.WithPageDefaults(0, 100)},
		{"neg_cache_entries", web.WithCacheConfig(-1, time.Second)},
		{"neg_cache_bytes", web.WithCacheByteLimits(-1, 100)},
		{"empty_ua", web.WithUserAgent("   ")},
		{"nil_http_client", web.WithHTTPClient(nil)},
		{"nil_lookup", web.WithLookupIP(nil)},
		{"nil_clock", web.WithClock(nil)},
		{"nil_search_provider", web.WithSearchProvider(nil)},
		{"unknown_search_provider", web.WithSearchConfig(web.SearchConfig{Provider: "unknown_provider"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := web.NewClient(tc.opt); !errors.Is(err, web.ErrInvalidConfig) {
				t.Fatalf("NewClient(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
