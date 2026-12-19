// Package web provides headless internet search, SSRF-hardened webpage fetching,
// pure-stdlib HTML main-content extraction, and bounded LRU+TTL paginated page caching.
//
// # Outbound Proxy & SSRF Security Boundary
//
// By default (when no proxy is configured), Client connects directly and enforces both
// URL-level and dial-time SSRF protection: only http/https URLs without userinfo are
// allowed, localhost/*.local/*.internal hostnames and non-public IP addresses (loopback,
// RFC 1918, link-local, CGNAT, 198.18.0.0/15, reserved IPv4/IPv6 ranges) are blocked, and
// DNS resolution is validated per dial to prevent DNS rebinding. If direct DNS resolves a
// hostname into 198.18.0.0/15 (RFC 2544, commonly used by local TUN proxies in Fake-IP
// mode), Client returns ErrBlockedHost with guidance to configure an explicit proxy or
// adjust fake-ip-filter / redir-host.
//
// Trusted outbound proxies (http, https, socks5, socks5h) are supported via WithProxyConfig /
// WithProxyURL or automatically from environment variables with precedence:
//
//   - ERI_WEB_PROXY="direct"|"none"|"off": force direct connections, ignoring standard proxy vars.
//   - ERI_WEB_PROXY=<url>: use this trusted proxy for both http and https requests.
//   - HTTP_PROXY / http_proxy, HTTPS_PROXY / https_proxy, ALL_PROXY / all_proxy: standard fallback.
//   - ERI_WEB_NO_PROXY (falling back to NO_PROXY / no_proxy): comma-separated bypass list.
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
