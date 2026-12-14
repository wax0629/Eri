// Package workspace provides headless local directory/Worktree bindings,
// one-time workspace trust enforcement, path-sandboxed file primitives,
// shell/process execution, and per-action Git/edit diff utilities.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package workspace
