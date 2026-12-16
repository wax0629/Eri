// Package web provides headless internet search, SSRF-hardened webpage fetching,
// pure-stdlib HTML main-content extraction, and bounded LRU+TTL paginated page caching.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package web
