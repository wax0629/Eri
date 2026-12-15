// Package workspace provides headless local directory/Worktree bindings,
// workspace-confined read-only file browsing, unfenced host-path file
// primitives for tools, and per-action Git/edit diff utilities.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package workspace
