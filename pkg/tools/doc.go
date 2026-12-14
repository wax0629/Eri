// Package tools defines the model-visible standard tools (read, write, edit, bash,
// search, task) and narrow resource-routing capability interfaces injected by hosts.
//
// Dependency boundary: Layer 4 standard tools; MAY import pkg/core/... only; MUST NOT import pkg/modules/* or internal/*.
package tools
