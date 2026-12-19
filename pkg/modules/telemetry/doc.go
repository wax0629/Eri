// Package telemetry provides actual wire-request capture, content-addressed SHA-256
// deduplication, ContextManifest inspection, byte-exact sanitized request reconstruction,
// credential redaction, and an independent persistent detail-capture toggle (#7 U6).
//
// All telemetry tables live in the local SQLite state.db under migration namespace
// "telemetry" via store.WithMigration / RegisterMigrations. Historical wire-call snapshots,
// manifests, and content chunks are strictly immutable once persisted so later file, memory,
// or compaction mutations never contaminate prior snapshots.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import
// pkg/tools, other pkg/modules/*, or internal/*.
package telemetry
