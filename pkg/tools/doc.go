// Package tools defines the model-visible standard tools (read, write, edit, bash,
// search, task) and narrow resource-routing capability interfaces injected by hosts.
//
// Unified blob:// retrieval: UnifiedBlobReader implements BlobReader across both
// storage tiers—paginating inline (<= 64 KiB) outputs directly from immutable SQLite
// actions records and externalized (> 64 KiB) outputs from <HomeDir>/blobs/<action_id>.txt
// via FSBlobReader—enforces session lineage and Fork/Handoff sequence boundaries, rejects
// non-terminal/blocked/manually-resolved records without original tool output with
// ErrBlobUnavailable, and returns ErrBlobMissingLocally ("原文仅存于原执行设备") when a
// recorded externalized blob_path is absent on the local machine.
//
// Dependency boundary: Layer 4 standard tools; MAY import pkg/core/... only; MUST NOT import pkg/modules/* or internal/*.
package tools
