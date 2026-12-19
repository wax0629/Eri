// Package web provides headless internet search, SSRF-hardened webpage fetching,
// pure-stdlib HTML main-content extraction, and bounded LRU+TTL paginated page caching.
//
// # Built-in Search Providers & Auto Fallback Chain
//
// Client supports pluggable SearchProvider implementations as well as built-in HTTP search
// providers configured via WithSearchConfig or SearchConfigFromEnv:
//
//   - SearchProviderAuto (default, or ERI_WEB_SEARCH_PROVIDER="" / "auto"): builds an ordered
//     fallback chain from configured credentials/endpoints in priority order:
//     Tavily (TAVILY_API_KEY) -> Brave (BRAVE_API_KEY) -> Exa REST API (EXA_API_KEY) ->
//     SearXNG (SEARXNG_URL) -> generic JSON (ERI_WEB_SEARCH_ENDPOINT when SEARXNG_URL is unset),
//     followed by the keyless fallback tail: Exa hosted MCP (https://mcp.exa.ai/mcp) -> DuckDuckGo HTML
//     (https://html.duckduckgo.com/html/). ERI_WEB_SEARCH_ENDPOINT and ERI_WEB_SEARCH_API_KEY each
//     bind to at most one provider so custom gateway overrides stay compatible and generic credentials
//     are never sent to multiple origins.
//   - On transient upstream failures only — HTTP 408/429/5xx, HTTP 202 anti-bot responses,
//     ErrSearchUnavailable, per-request ErrTimeout (when caller context is still active),
//     ErrUnreachable, or malformed upstream payloads — SearchProviderAuto automatically falls back
//     to the next provider in the chain. Client/auth/policy errors (HTTP 400/401/403/404,
//     ErrInvalidConfig, ErrInvalidURL, ErrBlockedHost, ErrTooManyRedirects, ErrBodyTooLarge, and
//     caller context cancellation) fail fast without sending the query to fallback providers.
//     SearchResult.Provider records the exact provider that served the hits (e.g. "tavily", "brave",
//     "exa", "exa-mcp", "searxng", "json", "duckduckgo"). If every provider fails, Search returns
//     an ErrSearchUnavailable error aggregating each provider's cause.
//   - Explicit single providers (ERI_WEB_SEARCH_PROVIDER=tavily|brave|exa|exa-mcp|searxng|json|duckduckgo|disabled):
//     execute strictly against the selected provider (or disabled) without silent fallback.
//     When ERI_WEB_SEARCH_PROVIDER=exa is selected, Exa uses the official REST API
//     (https://api.exa.ai/search with x-api-key) if EXA_API_KEY / ERI_WEB_SEARCH_API_KEY is set,
//     and otherwise uses the keyless hosted MCP endpoint (https://mcp.exa.ai/mcp, JSON-RPC 2.0 over
//     HTTP/streaming SSE). ERI_WEB_SEARCH_PROVIDER=exa-mcp explicitly pins keyless Exa MCP.
//   - All search providers reuse Client's outbound proxy routing, per-provider isolated SSRF trust
//     origins, per-request timeout, multi-hop cross-origin credential stripping (with cross-origin
//     redirects refused for authenticated or non-GET requests), and response body byte caps. API keys
//     are never written into error messages or logs, and no CAPTCHA bypass logic is used.
//
// # Outbound Proxy, System Proxy & SSRF Security Boundary
//
// By default (when no proxy is configured or active in the OS), Client connects directly
// and enforces both URL-level and dial-time SSRF protection: only http/https URLs without
// userinfo are allowed, localhost/*.local/*.internal hostnames and non-public IP addresses
// (loopback, RFC 1918, link-local, CGNAT, 198.18.0.0/15, reserved IPv4/IPv6 ranges) are
// blocked, and DNS resolution is validated per dial to prevent DNS rebinding. If direct
// DNS resolves a hostname into 198.18.0.0/15 (RFC 2544, commonly used by local TUN proxies
// in Fake-IP mode), Client returns ErrBlockedHost with guidance to configure a proxy,
// enable ERI_WEB_ALLOW_CIDRS=198.18.0.0/15, or adjust fake-ip-filter / redir-host.
//
// Trusted outbound proxies (http, https, socks5, socks5h) are supported via WithProxyConfig /
// WithProxyURL or automatically with the following precedence:
//
//   - ERI_WEB_PROXY="direct"|"none"|"off": force direct connections, ignoring standard proxy vars and OS system proxy.
//   - ERI_WEB_PROXY=<url>: use this trusted proxy for both http and https requests.
//   - HTTP_PROXY / http_proxy, HTTPS_PROXY / https_proxy, ALL_PROXY / all_proxy: standard fallback.
//   - OS system proxy (automatic zero-CGO fallback when no proxy env vars are set):
//     macOS `/usr/sbin/scutil --proxy` (top-level dictionary only) and Windows HKCU Internet
//     Settings (`ProxyEnable`/`ProxyServer`/`ProxyOverride`). Invalid or unsupported implicit
//     OS proxy entries safely degrade to direct connections rather than failing Client startup.
//   - ERI_WEB_NO_PROXY (falling back to NO_PROXY / no_proxy, merged with OS bypass lists): comma-separated bypass list.
//   - ERI_WEB_ALLOW_CIDRS / WithAllowedCIDRs: optional explicit IP/CIDR exemption list (e.g. "198.18.0.0/15"
//     for pure TUN Fake-IP setups without an HTTP/HTTPS proxy). Never exempts localhost/*.local/*.internal
//     hostnames or non-listed private/loopback/link-local addresses; for 198.18.0.0/15, exemption applies
//     strictly to DNS-resolved public hostnames while bare 198.18.x.y IP literals and redirects stay blocked.
//
// Even when routing through a trusted proxy, Client enforces URL-level checks on the initial
// URL and every redirect hop (http/https only, no userinfo, reject localhost/*.local/*.internal
// and non-public IP literals), caps redirect count/loops, strips sensitive headers across
// origins, enforces response body size/type limits, and restricts dial-time private-network
// exceptions strictly to the active configured proxy host:port (all bypassed/NO_PROXY traffic
// still undergoes full dial-time DNS + IP SSRF checks). Because the proxy performs remote DNS
// resolution for proxied public hostnames, preventing proxy-side DNS rebinding to internal
// networks remains part of the trusted proxy's own egress policy.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package web
