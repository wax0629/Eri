package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

const (
	// EnvProxy configures an explicit trusted outbound proxy URL for web search and webpage reads
	// (e.g. "http://127.0.0.1:7897", "socks5h://127.0.0.1:1080").
	// Set to "direct", "none", or "off" to force direct connections and ignore HTTP_PROXY/HTTPS_PROXY.
	EnvProxy = "ERI_WEB_PROXY"
	// EnvNoProxy overrides the comma-separated host/CIDR bypass list for outbound web proxy routing
	// (falls back to NO_PROXY / no_proxy when unset).
	EnvNoProxy = "ERI_WEB_NO_PROXY"
	// EnvAllowCIDRs configures an optional comma-separated list of IP addresses or CIDR ranges
	// explicitly exempted from SSRF IP blocking (e.g. "198.18.0.0/15" when using a local TUN proxy
	// in Fake-IP mode without configuring an HTTP/HTTPS proxy). For 198.18.0.0/15 (Fake-IP pool),
	// exemption applies only to DNS-resolved public hostnames; bare 198.18.x.y IP literals in URLs
	// and redirect Location headers remain strictly blocked.
	EnvAllowCIDRs = "ERI_WEB_ALLOW_CIDRS"
)

// ProxyConfig configures optional trusted outbound proxy routing for Client.
// When Direct is true, all requests connect directly with full dial-time SSRF protection,
// ignoring proxy URLs and process proxy environment variables.
type ProxyConfig struct {
	Direct     bool   // Force direct connections without using any outbound proxy.
	HTTPProxy  string // Trusted proxy URL for http:// requests (e.g. "http://127.0.0.1:7897").
	HTTPSProxy string // Trusted proxy URL for https:// requests (e.g. "http://127.0.0.1:7897").
	NoProxy    string // Comma-separated hostnames, domain suffixes, IPs, or CIDRs that bypass the proxy.
}

// ProxyConfigFromEnv builds a ProxyConfig from Eri and standard process proxy environment variables.
//
// Precedence:
//  1. ERI_WEB_PROXY="direct"|"none"|"off" forces direct connections (ignoring HTTP_PROXY/HTTPS_PROXY).
//  2. ERI_WEB_PROXY=<url> configures both http and https proxy routing.
//  3. Standard HTTP_PROXY/http_proxy, HTTPS_PROXY/https_proxy, and ALL_PROXY/all_proxy fallback.
//  4. ERI_WEB_NO_PROXY overrides NO_PROXY/no_proxy for the proxy bypass list.
func ProxyConfigFromEnv() ProxyConfig {
	return ProxyConfigFromEnvWithLookup(os.Getenv)
}

// ProxyConfigFromEnvWithLookup builds a ProxyConfig using a custom environment lookup function.
// It inspects environment variables only and never probes OS system proxy settings.
func ProxyConfigFromEnvWithLookup(lookup func(string) string) ProxyConfig {
	pc, _, _ := proxyConfigFromEnvWithLookup(lookup)
	return pc
}

// ProxyConfigFromEnvOrSystem resolves proxy settings from process environment variables first
// (ERI_WEB_PROXY, HTTP_PROXY, HTTPS_PROXY, ALL_PROXY, ERI_WEB_NO_PROXY, NO_PROXY), falling back
// to OS system proxy settings (macOS scutil --proxy, Windows Internet Settings) only when no
// proxy environment variable is configured and ERI_WEB_PROXY is not set to "direct"/"none"/"off".
func ProxyConfigFromEnvOrSystem() ProxyConfig {
	return proxyConfigFromEnvOrSystemWith(os.Getenv, detectSystemProxy)
}

func proxyConfigFromEnvOrSystemWith(lookup func(string) string, systemFn func() ProxyConfig) ProxyConfig {
	pc, explicit, envNoProxy := proxyConfigFromEnvWithLookup(lookup)
	if explicit {
		return pc
	}
	if systemFn == nil {
		return ProxyConfig{Direct: true}
	}
	sys := sanitizeImplicitSystemProxy(systemFn())
	if sys.Direct || (sys.HTTPProxy == "" && sys.HTTPSProxy == "") {
		return ProxyConfig{Direct: true}
	}
	sys.NoProxy = mergeNoProxyLists(sys.NoProxy, envNoProxy)
	return sys
}

// sanitizeImplicitSystemProxy isolates NewClient construction from invalid or unsupported OS-level
// system proxy entries (e.g. legacy socks4:// or stale enterprise settings) by discarding invalid
// implicit entries and falling back to Direct when none remain valid. Explicit WithProxy* options
// and proxy environment variables still fail fast with ErrInvalidConfig.
func sanitizeImplicitSystemProxy(pc ProxyConfig) ProxyConfig {
	if pc.Direct {
		return ProxyConfig{Direct: true}
	}
	if strings.TrimSpace(pc.HTTPProxy) == "" || isDirectProxySentinel(pc.HTTPProxy) {
		pc.HTTPProxy = ""
	} else if _, _, err := parseProxyURL(pc.HTTPProxy); err != nil {
		pc.HTTPProxy = ""
	}
	if strings.TrimSpace(pc.HTTPSProxy) == "" || isDirectProxySentinel(pc.HTTPSProxy) {
		pc.HTTPSProxy = ""
	} else if _, _, err := parseProxyURL(pc.HTTPSProxy); err != nil {
		pc.HTTPSProxy = ""
	}
	if pc.HTTPProxy == "" && pc.HTTPSProxy == "" {
		return ProxyConfig{Direct: true}
	}
	return pc
}

func proxyConfigFromEnvWithLookup(lookup func(string) string) (pc ProxyConfig, explicit bool, envNoProxy string) {
	if lookup == nil {
		return ProxyConfig{Direct: true}, false, ""
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(lookup(k)); v != "" {
				return v
			}
		}
		return ""
	}

	noProxy := get(EnvNoProxy, "NO_PROXY", "no_proxy")
	if explicitProxy := get(EnvProxy); explicitProxy != "" {
		if isDirectProxySentinel(explicitProxy) {
			return ProxyConfig{Direct: true}, true, noProxy
		}
		return ProxyConfig{
			HTTPProxy:  explicitProxy,
			HTTPSProxy: explicitProxy,
			NoProxy:    noProxy,
		}, true, noProxy
	}

	allProxy := get("ALL_PROXY", "all_proxy")
	httpProxy := get("HTTP_PROXY", "http_proxy")
	httpsProxy := get("HTTPS_PROXY", "https_proxy")
	if httpProxy == "" {
		httpProxy = allProxy
	}
	if httpsProxy == "" {
		httpsProxy = allProxy
	}
	if httpProxy == "" && httpsProxy == "" {
		return ProxyConfig{Direct: true}, false, noProxy
	}
	return ProxyConfig{
		HTTPProxy:  httpProxy,
		HTTPSProxy: httpsProxy,
		NoProxy:    noProxy,
	}, true, noProxy
}

// AllowedCIDRsFromEnv parses ERI_WEB_ALLOW_CIDRS into a slice of trimmed IP/CIDR entries.
func AllowedCIDRsFromEnv() []string {
	return AllowedCIDRsFromEnvWithLookup(os.Getenv)
}

// AllowedCIDRsFromEnvWithLookup parses ERI_WEB_ALLOW_CIDRS using a custom lookup function.
func AllowedCIDRsFromEnvWithLookup(lookup func(string) string) []string {
	if lookup == nil {
		return nil
	}
	raw := strings.TrimSpace(lookup(EnvAllowCIDRs))
	if raw == "" {
		return nil
	}
	var out []string
	for _, entry := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseAllowedCIDRs(entries []string) ([]netip.Prefix, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: allowed CIDR entry must not be empty", ErrInvalidConfig)
		}
		if strings.Contains(trimmed, "/") {
			prefix, err := netip.ParsePrefix(trimmed)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid allowed CIDR %q: %w", ErrInvalidConfig, trimmed, err)
			}
			// Normalize IPv4-mapped IPv6 prefixes and mask host bits cleanly.
			addr := prefix.Addr().Unmap()
			bits := prefix.Bits()
			if prefix.Addr().Is4In6() && bits >= 96 {
				bits -= 96
			}
			out = append(out, netip.PrefixFrom(addr, bits).Masked())
			continue
		}
		addr, err := netip.ParseAddr(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid allowed IP/CIDR %q: %w", ErrInvalidConfig, trimmed, err)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

func isDirectProxySentinel(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "direct", "none", "off":
		return true
	default:
		return false
	}
}

type proxyDialTarget struct {
	host string
	port string
}

func (t *proxyDialTarget) matchesHostPort(host, port string) bool {
	if t == nil {
		return false
	}
	return normalizeHostname(host) == t.host && port == t.port
}

type resolvedProxy struct {
	httpProxy   *url.URL
	httpTarget  *proxyDialTarget
	httpsProxy  *url.URL
	httpsTarget *proxyDialTarget
	noProxy     noProxyMatcher
}

func resolveProxyConfig(pc ProxyConfig) (*resolvedProxy, error) {
	if pc.Direct {
		return nil, nil
	}
	httpRaw := pc.HTTPProxy
	httpsRaw := pc.HTTPSProxy
	if strings.TrimSpace(httpRaw) == "" || isDirectProxySentinel(httpRaw) {
		if !hasControlChar(httpRaw) {
			httpRaw = ""
		}
	}
	if strings.TrimSpace(httpsRaw) == "" || isDirectProxySentinel(httpsRaw) {
		if !hasControlChar(httpsRaw) {
			httpsRaw = ""
		}
	}
	if httpRaw == "" && httpsRaw == "" {
		return nil, nil
	}

	rp := &resolvedProxy{
		noProxy: parseNoProxy(pc.NoProxy),
	}
	if httpRaw != "" {
		u, target, err := parseProxyURL(httpRaw)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid http proxy: %w", ErrInvalidConfig, err)
		}
		rp.httpProxy = u
		rp.httpTarget = target
	}
	if httpsRaw != "" {
		u, target, err := parseProxyURL(httpsRaw)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid https proxy: %w", ErrInvalidConfig, err)
		}
		rp.httpsProxy = u
		rp.httpsTarget = target
	}
	return rp, nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func parseProxyURL(raw string) (*url.URL, *proxyDialTarget, error) {
	if !utf8.ValidString(raw) {
		return nil, nil, fmt.Errorf("proxy URL must be valid UTF-8")
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return nil, nil, fmt.Errorf("proxy URL must not contain control characters")
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil, fmt.Errorf("proxy URL is empty")
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return nil, nil, fmt.Errorf("proxy URL must not contain whitespace")
	}

	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return nil, nil, fmt.Errorf("malformed proxy URL (%s)", redactProxyRaw(trimmed))
	}

	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, nil, fmt.Errorf("unsupported proxy scheme %q (allowed: http, https, socks5, socks5h)", parsed.Scheme)
	}
	parsed.Scheme = scheme

	host := parsed.Hostname()
	if parsed.Host == "" || host == "" {
		return nil, nil, fmt.Errorf("proxy URL missing host")
	}
	if port := parsed.Port(); port != "" {
		p, portErr := strconv.Atoi(port)
		if portErr != nil || p < 1 || p > 65535 {
			return nil, nil, fmt.Errorf("invalid proxy port %q", port)
		}
	}

	target := &proxyDialTarget{
		host: normalizeHostname(host),
		port: effectiveProxyPort(parsed),
	}
	return parsed, target, nil
}

func effectiveProxyPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "socks5", "socks5h":
		return "1080"
	default:
		return "80"
	}
}

// redactProxyRaw ensures proxy credentials (userinfo) are never echoed into error strings.
func redactProxyRaw(raw string) string {
	if idx := strings.LastIndex(raw, "@"); idx >= 0 {
		if schemeIdx := strings.Index(raw, "://"); schemeIdx >= 0 && schemeIdx < idx {
			return raw[:schemeIdx+3] + "***@" + raw[idx+1:]
		}
		return "***@" + raw[idx+1:]
	}
	return raw
}

func (p *resolvedProxy) proxyForRequest(req *http.Request, trusted trustedOriginSet) (*url.URL, *proxyDialTarget) {
	if p == nil || req == nil || req.URL == nil {
		return nil, nil
	}
	host := normalizeHostname(req.URL.Hostname())
	port := effectiveURLPort(req.URL)

	// Loopback hosts never route through an external outbound proxy (matching Go stdlib httpproxy).
	if isLoopbackHost(host) {
		return nil, nil
	}
	// Self-hosted local/LAN/container/Tailscale trusted search origins bypass external proxies.
	if len(trusted) > 0 && trusted.matchesURL(req.URL) && isPrivateTrustedSearchHost(host) {
		return nil, nil
	}
	if p.noProxy.matches(host, port) {
		return nil, nil
	}

	switch strings.ToLower(req.URL.Scheme) {
	case "http":
		return p.httpProxy, p.httpTarget
	case "https":
		return p.httpsProxy, p.httpsTarget
	default:
		return nil, nil
	}
}

// isPrivateTrustedSearchHost reports whether an operator-configured trusted search endpoint host
// targets a local, LAN, container, or Tailscale tailnet host that should bypass external outbound
// proxies. It is scoped strictly to trusted search origins and is never used for URL SSRF blocking.
func isPrivateTrustedSearchHost(hostname string) bool {
	h := normalizeHostname(hostname)
	if h == "" {
		return false
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return isBlockedAddr(ip)
	}
	// Single-label container/intranet hostnames (e.g. "searxng") have no dot or IPv6 colon.
	if !strings.Contains(h, ".") && !strings.Contains(h, ":") {
		return true
	}
	return h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".home.arpa") ||
		strings.HasSuffix(h, ".lan") ||
		strings.HasSuffix(h, ".ts.net")
}

func (p *resolvedProxy) proxyFunc(trusted trustedOriginSet) func(*http.Request) (*url.URL, error) {
	if p == nil {
		return nil
	}
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, target := p.proxyForRequest(req, trusted)
		if state := proxyRouteStateFromContext(req.Context()); state != nil {
			state.active.Store(target)
		}
		return proxyURL, nil
	}
}

type proxyRouteStateKey struct{}

type proxyRouteState struct {
	active atomic.Pointer[proxyDialTarget]
}

func withProxyRouteState(ctx context.Context) context.Context {
	return context.WithValue(ctx, proxyRouteStateKey{}, &proxyRouteState{})
}

func proxyRouteStateFromContext(ctx context.Context) *proxyRouteState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(proxyRouteStateKey{}).(*proxyRouteState)
	return state
}

type noProxyRule struct {
	prefix netip.Prefix
	hasNet bool
	ip     netip.Addr
	hasIP  bool
	domain string
	port   string
}

type noProxyMatcher struct {
	matchAll    bool
	matchSimple bool
	rules       []noProxyRule
}

func parseNoProxy(raw string) noProxyMatcher {
	var m noProxyMatcher
	for _, entry := range strings.Split(raw, ",") {
		e := strings.ToLower(strings.TrimSpace(entry))
		if e == "" {
			continue
		}
		if e == "*" {
			m.matchAll = true
			return m
		}
		if e == "<local>" {
			m.matchSimple = true
			continue
		}
		if prefix, err := netip.ParsePrefix(e); err == nil {
			m.rules = append(m.rules, noProxyRule{prefix: prefix, hasNet: true})
			continue
		}
		if prefix, ok := parseWildcardIPv4Prefix(e); ok {
			m.rules = append(m.rules, noProxyRule{prefix: prefix, hasNet: true})
			continue
		}
		hostPart := e
		portPart := ""
		if h, p, err := net.SplitHostPort(e); err == nil {
			hostPart = h
			portPart = p
		} else {
			hostPart = strings.TrimPrefix(strings.TrimSuffix(e, "]"), "[")
		}
		if ip, err := netip.ParseAddr(hostPart); err == nil {
			m.rules = append(m.rules, noProxyRule{ip: ip.Unmap(), hasIP: true, port: portPart})
			continue
		}
		domain := strings.TrimPrefix(hostPart, "*.")
		domain = strings.TrimPrefix(strings.TrimSuffix(domain, "."), ".")
		if domain == "" {
			continue
		}
		m.rules = append(m.rules, noProxyRule{domain: domain, port: portPart})
	}
	return m
}

// parseWildcardIPv4Prefix converts Windows/macOS wildcard IPv4 bypass entries such as
// "10.*", "192.168.*", or "172.16.1.*" into equivalent netip.Prefix CIDR rules.
func parseWildcardIPv4Prefix(entry string) (netip.Prefix, bool) {
	if !strings.HasSuffix(entry, ".*") {
		return netip.Prefix{}, false
	}
	stem := strings.TrimSuffix(entry, ".*")
	parts := strings.Split(stem, ".")
	if len(parts) < 1 || len(parts) > 3 {
		return netip.Prefix{}, false
	}
	var octets [4]byte
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return netip.Prefix{}, false
		}
		octets[i] = byte(n)
	}
	return netip.PrefixFrom(netip.AddrFrom4(octets), len(parts)*8), true
}

func (m noProxyMatcher) matches(host, port string) bool {
	if m.matchAll {
		return true
	}
	normHost := normalizeHostname(host)
	if m.matchSimple && !strings.Contains(normHost, ".") && !strings.Contains(normHost, ":") {
		return true
	}
	if len(m.rules) == 0 {
		return false
	}
	ip, parseErr := netip.ParseAddr(normHost)
	isIP := parseErr == nil
	if isIP {
		ip = ip.Unmap()
	}

	for _, r := range m.rules {
		if r.port != "" && r.port != port {
			continue
		}
		switch {
		case r.hasNet:
			if isIP && r.prefix.Contains(ip) {
				return true
			}
		case r.hasIP:
			if isIP && r.ip == ip {
				return true
			}
		default:
			if normHost == r.domain || strings.HasSuffix(normHost, "."+r.domain) {
				return true
			}
		}
	}
	return false
}
