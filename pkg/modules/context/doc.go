// Package context provides SQLite state migrations, physical context budget
// thresholds, anchored input token estimation, Layer 3 token-protected tail
// boundary calculation, Tier 1 zero-model full-clear observation masking with
// minimalist blob://<action_id> placeholders, Tier 2 bounded 6-section anchored
// compaction with net-gain circuit breaking, manual /compact and /handoff
// workflows, transactional cross-compaction ForkHook, and core.Runtime wiring.
//
// All persisted state lives in module-owned tables under migration namespace
// "context" (context_mask_state, context_mask_events, context_layer1_events,
// and context_compactions) without mutating the immutable core messages table
// (Issue #5 §3.2 Invariant #5).
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT
// import pkg/tools, other pkg/modules/*, or internal/*.
package context
