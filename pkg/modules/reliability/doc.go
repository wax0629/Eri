// Package reliability provides per-action crash recovery (ACCEPTED/pending/UNKNOWN)
// and soft-feedback-first Watchdog doom-loop guards.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package reliability
