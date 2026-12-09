// Package telemetry provides SQLite spans tracing, ContextManifest inspection APIs,
// and unified 5-bucket cost/cache-hit reporting.
//
// Dependency boundary: Layer 4 extension; MAY import pkg/core/... only; MUST NOT import other pkg/ext/* or internal/*.
package telemetry
