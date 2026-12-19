// Package telemetry provides actual wire-request capture, content-addressed SHA-256
// deduplication, sub-block ContextManifest inspection, byte-exact sanitized request
// reconstruction, credential redaction, session telemetry cleanup/orphan-chunk GC, and an
// independent persistent detail-capture toggle (#7 U6).
//
// All telemetry tables live in the local SQLite state.db under migration namespace
// "telemetry" via store.WithMigration / RegisterMigrations. Historical wire-call snapshots,
// manifests, and content chunks are strictly immutable once persisted (UPDATE is rejected at
// the SQLite trigger layer) so later file, memory, or compaction mutations never contaminate
// prior snapshots. Callers that need explicit retention cleanup when deleting a session may
// invoke Recorder.DeleteSessionCalls and Recorder.PruneOrphanChunks without affecting shared
// chunks referenced by other sessions.
//
// Read-only stores that have not yet run telemetry migrations degrade gracefully to an
// empty-history read-only view (defaulting DetailCaptureEnabled to true and rejecting writes
// with store.ErrReadOnly).
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import
// pkg/tools, other pkg/modules/*, or internal/*.
package telemetry
