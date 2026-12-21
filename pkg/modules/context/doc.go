// Package context provides SQLite state migrations, three-line context budget
// thresholds, anchored input token estimation, and Tier 1 zero-model hysteretic
// observation masking with deterministic blob://<action_id> placeholders.
//
// All persisted state lives in module-owned tables under migration namespace
// "context" (context_mask_state and context_compactions) without mutating the
// immutable core messages table (Issue #5 §3.2 Invariant #5).
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT
// import pkg/tools, other pkg/modules/*, or internal/*.
package context
