package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// fakeIPBenchmarkPrefix is RFC 2544 (198.18.0.0/15), also commonly repurposed by local TUN proxies
// (such as Clash / Mihomo / Surge) in Fake-IP DNS mode.
var fakeIPBenchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")

// extraBlockedPrefixes covers special-purpose IP ranges that are not flagged by IsPrivate or
// !IsGlobalUnicast in all Go versions (e.g., CGNAT, TEST-NET, benchmarking, reserved, NAT64).
var extraBlockedPrefixes = mustParsePrefixes([]string{
	"0.0.0.0/8",       // "This host on this network" (RFC 1122 / RFC 6890)
	"100.64.0.0/10",   // Shared Address Space / CGNAT (RFC 6598)
	"192.0.0.0/24",    // IETF Protocol Assignments
	"192.0.2.0/24",    // TEST-NET-1
	"198.18.0.0/15",   // Benchmarking (RFC 2544) / common TUN Fake-IP pool
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"240.0.0.0/4",     // Reserved / Class E + limited broadcast
	"::/96",           // Deprecated IPv4-compatible IPv6 addresses (RFC 4291)
	"::ffff:0:0:0/96", // IPv4-translated / SIIT addresses (RFC 2765)
	"100::/64",        // IPv6 Discard-Only (RFC 6666)
	"2001:db8::/32",   // IPv6 Documentation (RFC 3849)
	"2002::/16",       // 6to4 IPv6-to-IPv4 relay addresses (RFC 3056)
	"64:ff9b::/96",    // NAT64 Well-Known Prefix (RFC 6052)
	"64:ff9b:1::/48",  // NAT64 Local-Use Prefix (RFC 8215)
})

// trustedOrigin identifies a single operator-configured HTTP(S) origin (scheme + host + port)
// allowed to reach private/loopback networks for search requests without relaxing ReadPage or
// cross-origin redirects.
type trustedOrigin struct {
	scheme string
	host   string
	port   string
}

func normalizeHostname(hostname string) string {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.Unmap().String()
	}
	return h
}

func isLoopbackHost(hostname string) bool {
	h := normalizeHostname(hostname)
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.Unmap().IsLoopback()
	}
	return false
}

func isFakeIPRange(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	return fakeIPBenchmarkPrefix.Contains(ip.Unmap())
}

func effectiveURLPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func parseTrustedOrigin(rawURL string) (*trustedOrigin, error) {
	parsed, _, err := validateHTTPURLWithTrust(rawURL, true, nil, nil)
	if err != nil {
		return nil, err
	}
	return &trustedOrigin{
		scheme: parsed.Scheme,
		host:   normalizeHostname(parsed.Hostname()),
		port:   effectiveURLPort(parsed),
	}, nil
}

func (o *trustedOrigin) matchesURL(u *url.URL) bool {
	if o == nil || u == nil {
		return false
	}
	return strings.EqualFold(u.Scheme, o.scheme) &&
		normalizeHostname(u.Hostname()) == o.host &&
		effectiveURLPort(u) == o.port
}

func (o *trustedOrigin) matchesHostPort(host, port string) bool {
	if o == nil {
		return false
	}
	return normalizeHostname(host) == o.host && port == o.port
}

func mustParsePrefixes(raw []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func validateHTTPURL(raw string, allowPrivate bool, allowedCIDRs []netip.Prefix) (*url.URL, string, error) {
	return validateHTTPURLWithTrust(raw, allowPrivate, nil, allowedCIDRs)
}

func validateHTTPURLWithTrust(raw string, allowPrivate bool, trusted *trustedOrigin, allowedCIDRs []netip.Prefix) (*url.URL, string, error) {
	if !utf8.ValidString(raw) {
		return nil, "", fmt.Errorf("%w: URL must be valid UTF-8", ErrInvalidURL)
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return nil, "", fmt.Errorf("%w: URL must not contain control characters", ErrInvalidURL)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", fmt.Errorf("%w: URL is required", ErrInvalidURL)
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return nil, "", fmt.Errorf("%w: URL must not contain whitespace", ErrInvalidURL)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrInvalidURL, err)
	}
	if err := validateParsedHTTPURL(parsed, allowPrivate, trusted, allowedCIDRs); err != nil {
		return nil, "", err
	}
	cacheKey := canonicalCacheURL(parsed)
	return parsed, cacheKey, nil
}

func validateParsedHTTPURL(u *url.URL, allowPrivate bool, trusted *trustedOrigin, allowedCIDRs []netip.Prefix) error {
	if u == nil {
		return fmt.Errorf("%w: URL is nil", ErrInvalidURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q (only http and https are allowed)", ErrInvalidURL, u.Scheme)
	}
	u.Scheme = scheme
	if u.User != nil {
		return fmt.Errorf("%w: URL userinfo credentials are not allowed", ErrInvalidURL)
	}
	host := u.Hostname()
	if u.Host == "" || host == "" {
		return fmt.Errorf("%w: URL missing host", ErrInvalidURL)
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("%w: invalid port %q", ErrInvalidURL, port)
		}
	}
	u.Host = strings.ToLower(u.Host)
	return checkHostAllowed(host, allowPrivate || trusted.matchesURL(u), allowedCIDRs)
}

func canonicalCacheURL(u *url.URL) string {
	cp := *u
	cp.Scheme = strings.ToLower(cp.Scheme)
	cp.Host = strings.ToLower(cp.Host)
	cp.Fragment = ""
	cp.RawFragment = ""
	return cp.String()
}

func checkHostAllowed(hostname string, allowPrivate bool, allowedCIDRs []netip.Prefix) error {
	if allowPrivate {
		return nil
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	if h == "" {
		return fmt.Errorf("%w: empty hostname", ErrBlockedHost)
	}
	if h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") {
		return fmt.Errorf("%w: host %q is local/internal", ErrBlockedHost, hostname)
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		if isBlockedLiteralAddr(ip, allowedCIDRs) {
			return fmt.Errorf("%w: IP address %s is not publicly routable", ErrBlockedHost, ip.Unmap())
		}
	}
	return nil
}

// isBlockedLiteralAddr validates bare IP literals in URLs, redirect Location headers, and direct
// IP dials. RFC 2544 / TUN Fake-IP addresses (198.18.0.0/15) are never exempted as bare IP literals
// even when allowedCIDRs contains 198.18.0.0/15, preventing untrusted URLs or 302 redirects from
// targeting the host TUN interface (e.g. 198.18.0.1:<port>) or cached Fake-IP slots.
func isBlockedLiteralAddr(ip netip.Addr, allowedCIDRs []netip.Prefix) bool {
	if !ip.IsValid() {
		return true
	}
	unmapped := ip.Unmap()
	if isFakeIPRange(unmapped) {
		return true
	}
	return isBlockedAddrWithAllow(unmapped, allowedCIDRs)
}

func isBlockedAddrWithAllow(ip netip.Addr, allowedCIDRs []netip.Prefix) bool {
	if !ip.IsValid() {
		return true
	}
	unmapped := ip.Unmap()
	for _, prefix := range allowedCIDRs {
		if prefix.Contains(unmapped) {
			return false
		}
	}
	return isBlockedAddr(unmapped)
}

func isBlockedAddr(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	for _, prefix := range extraBlockedPrefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// lookupIPFunc resolves a hostname to netip.Addr entries for dial-time SSRF validation.
type lookupIPFunc func(ctx context.Context, host string) ([]netip.Addr, error)

func defaultLookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func newSafeDialContext(allowPrivate bool, trusted *trustedOrigin, proxy *resolvedProxy, allowedCIDRs []netip.Prefix, dialTimeout time.Duration, lookup lookupIPFunc) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	customLookup := lookup
	if lookup == nil {
		lookup = defaultLookupIP
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if allowPrivate {
			return dialer.DialContext(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid address %q: %w", ErrInvalidURL, addr, err)
		}

		// Trusted outbound proxy: when Transport.Proxy routed this request through a configured
		// proxy server, allow dialing that exact proxy host:port (commonly loopback/LAN) without
		// relaxing direct dial SSRF checks for bypassed/NO_PROXY targets or cross-origin redirects.
		if proxy != nil {
			if state := proxyRouteStateFromContext(ctx); state != nil {
				if target := state.active.Load(); target != nil && target.matchesHostPort(host, port) {
					return dialTrustedHostPort(ctx, dialer, customLookup, network, host, port)
				}
			}
		}

		// Operator-configured trusted search origin: allow dialing its exact host:port on private/loopback
		// networks without relaxing SSRF blocking for any other host/port (including cross-origin redirects).
		if trusted.matchesHostPort(host, port) {
			return dialTrustedHostPort(ctx, dialer, customLookup, network, host, port)
		}

		if err := checkHostAllowed(host, false, allowedCIDRs); err != nil {
			return nil, err
		}

		// IP literal: checkHostAllowed already validated isBlockedLiteralAddr(ip, allowedCIDRs); dial directly.
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}

		// Hostname: resolve once and validate every returned address to prevent DNS rebinding.
		addrs, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("%w: host %q resolved to no IP addresses", ErrUnreachable, host)
		}
		validAddrs := make([]netip.Addr, 0, len(addrs))
		for _, a := range addrs {
			if isBlockedAddrWithAllow(a, allowedCIDRs) {
				unmapped := a.Unmap()
				if isFakeIPRange(unmapped) {
					return nil, fmt.Errorf(
						"%w: host %q resolved to reserved/Fake-IP address %s (198.18.0.0/15); "+
							"if using a local TUN proxy in Fake-IP mode, set %s / HTTPS_PROXY, "+
							"set %s=198.18.0.0/15, or add the host to fake-ip-filter / switch DNS mode to redir-host",
						ErrBlockedHost, host, unmapped, EnvProxy, EnvAllowCIDRs,
					)
				}
				return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrBlockedHost, host, unmapped)
			}
			validAddrs = append(validAddrs, a.Unmap())
		}
		return dialFirstAddr(ctx, dialer, network, port, validAddrs)
	}
}

func dialTrustedHostPort(ctx context.Context, dialer *net.Dialer, customLookup lookupIPFunc, network, host, port string) (net.Conn, error) {
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
	}
	if customLookup == nil {
		return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
	}
	addrs, lookupErr := customLookup(ctx, host)
	if lookupErr != nil {
		return nil, lookupErr
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: host %q resolved to no IP addresses", ErrUnreachable, host)
	}
	return dialFirstAddr(ctx, dialer, network, port, addrs)
}

func dialFirstAddr(ctx context.Context, dialer *net.Dialer, network, port string, addrs []netip.Addr) (net.Conn, error) {
	var lastErr error
	for _, ip := range addrs {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func sameURLOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		normalizeHostname(a.Hostname()) == normalizeHostname(b.Hostname()) &&
		effectiveURLPort(a) == effectiveURLPort(b)
}

type blockCrossOriginRedirectKey struct{}

func withBlockCrossOriginRedirect(ctx context.Context) context.Context {
	return context.WithValue(ctx, blockCrossOriginRedirectKey{}, true)
}

func shouldBlockCrossOriginRedirect(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(blockCrossOriginRedirectKey{}).(bool)
	return v
}

func hasCustomSearchAuthHeader(headers map[string]string) bool {
	for name, val := range headers {
		if strings.TrimSpace(val) == "" {
			continue
		}
		switch http.CanonicalHeaderKey(name) {
		case "User-Agent", "Accept", "Accept-Encoding", "Accept-Language", "Content-Type":
			continue
		default:
			return true
		}
	}
	return false
}

func stripSensitiveHeaders(h http.Header) {
	h.Del("Authorization")
	h.Del("Cookie")
	h.Del("X-Api-Key")
	h.Del("X-Subscription-Token")
}

func makeCheckRedirect(maxRedirects int, allowPrivate bool, trusted *trustedOrigin, allowedCIDRs []netip.Prefix) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if err := validateParsedHTTPURL(req.URL, allowPrivate, trusted, allowedCIDRs); err != nil {
			return err
		}
		target := canonicalCacheURL(req.URL)
		for _, prev := range via {
			if prev != nil && prev.URL != nil && canonicalCacheURL(prev.URL) == target {
				return fmt.Errorf("%w: redirect loop detected at %s", ErrTooManyRedirects, req.URL.String())
			}
		}
		if len(via) > maxRedirects {
			return fmt.Errorf("%w: exceeded maximum of %d redirects", ErrTooManyRedirects, maxRedirects)
		}
		if len(via) > 0 && via[0] != nil && via[0].URL != nil {
			initialReq := via[0]
			initialURL := initialReq.URL
			leftInitialOrigin := !sameURLOrigin(initialURL, req.URL)
			if !leftInitialOrigin {
				for _, prev := range via[1:] {
					if prev != nil && prev.URL != nil && !sameURLOrigin(initialURL, prev.URL) {
						leftInitialOrigin = true
						break
					}
				}
			}
			if leftInitialOrigin {
				// Always strip credentials once any hop leaves the initial origin so Go's
				// net/http header copying from via[0] cannot re-attach secrets on multi-hop chains.
				stripSensitiveHeaders(req.Header)
				// Refuse cross-origin redirects for authenticated search requests or non-GET/body-bearing
				// requests (preventing 302/307/308 credential or search payload replay to third-party origins),
				// while allowing ordinary ReadPage GET redirects with sensitive headers stripped.
				if shouldBlockCrossOriginRedirect(initialReq.Context()) ||
					req.Body != nil ||
					req.GetBody != nil ||
					(initialReq.Method != "" && initialReq.Method != http.MethodGet && initialReq.Method != http.MethodHead) {
					return fmt.Errorf("%w: cross-origin redirect refused for authenticated or non-GET request to %s", ErrBlockedHost, req.URL.String())
				}
			}
		}
		return nil
	}
}
