// Package telemetry provides SQLite spans tracing, ContextManifest inspection APIs,
// and unified 5-bucket cost/cache-hit reporting.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package telemetry
