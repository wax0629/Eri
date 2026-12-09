// Package reliability provides per-action crash recovery (ACCEPTED/pending/UNKNOWN)
// and soft-feedback-first Watchdog doom-loop guards.
//
// Dependency boundary: Layer 4 extension; MAY import pkg/core/... only; MUST NOT import other pkg/ext/* or internal/*.
package reliability
