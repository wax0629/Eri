// Package store owns the pure-Go SQLite WAL persistence layer, core schema tables,
// transaction helpers, and extension migration registration hooks.
//
// Dependency boundary: Layer 2; MAY import pkg/core/model only.
package store
