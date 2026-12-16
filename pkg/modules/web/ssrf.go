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

// extraBlockedPrefixes covers special-purpose IP ranges that are not flagged by IsPrivate or
// !IsGlobalUnicast in all Go versions (e.g., CGNAT, TEST-NET, benchmarking, reserved, NAT64).
var extraBlockedPrefixes = mustParsePrefixes([]string{
	"100.64.0.0/10",   // Shared Address Space / CGNAT (RFC 6598)
	"192.0.0.0/24",    // IETF Protocol Assignments
	"192.0.2.0/24",    // TEST-NET-1
	"198.18.0.0/15",   // Benchmarking (RFC 2544)
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"240.0.0.0/4",     // Reserved / Class E + limited broadcast
	"100::/64",        // IPv6 Discard-Only (RFC 6666)
	"2001:db8::/32",   // IPv6 Documentation (RFC 3849)
	"64:ff9b::/96",    // NAT64 Well-Known Prefix (RFC 6052)
	"64:ff9b:1::/48",  // NAT64 Local-Use Prefix (RFC 8215)
})

func mustParsePrefixes(raw []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func validateHTTPURL(raw string, allowPrivate bool) (*url.URL, string, error) {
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
	if err := validateParsedHTTPURL(parsed, allowPrivate); err != nil {
		return nil, "", err
	}
	cacheKey := canonicalCacheURL(parsed)
	return parsed, cacheKey, nil
}

func validateParsedHTTPURL(u *url.URL, allowPrivate bool) error {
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
	return checkHostAllowed(host, allowPrivate)
}

func canonicalCacheURL(u *url.URL) string {
	cp := *u
	cp.Scheme = strings.ToLower(cp.Scheme)
	cp.Host = strings.ToLower(cp.Host)
	cp.Fragment = ""
	cp.RawFragment = ""
	return cp.String()
}

func checkHostAllowed(hostname string, allowPrivate bool) error {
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
		if isBlockedAddr(ip) {
			return fmt.Errorf("%w: IP address %s is not publicly routable", ErrBlockedHost, ip.Unmap())
		}
	}
	return nil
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

func newSafeDialContext(allowPrivate bool, dialTimeout time.Duration, lookup lookupIPFunc) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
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
		if err := checkHostAllowed(host, false); err != nil {
			return nil, err
		}

		// IP literal: dial the validated IP directly.
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if isBlockedAddr(ip) {
				return nil, fmt.Errorf("%w: IP address %s is not publicly routable", ErrBlockedHost, ip.Unmap())
			}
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
			if isBlockedAddr(a) {
				return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrBlockedHost, host, a.Unmap())
			}
			validAddrs = append(validAddrs, a.Unmap())
		}

		var lastErr error
		for _, ip := range validAddrs {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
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
}

func makeCheckRedirect(maxRedirects int, allowPrivate bool) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if err := validateParsedHTTPURL(req.URL, allowPrivate); err != nil {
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
		if len(via) > 0 && via[len(via)-1] != nil && via[len(via)-1].URL != nil {
			prevURL := via[len(via)-1].URL
			if !strings.EqualFold(prevURL.Scheme, req.URL.Scheme) || !strings.EqualFold(prevURL.Host, req.URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("X-Api-Key")
				req.Header.Del("X-Subscription-Token")
			}
		}
		return nil
	}
}
