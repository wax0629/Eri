// Package context provides two-tier context compaction (Tier 1 observation masking
// + read_blob + Tier 2 anchored summary) and the compactions storage migration.
//
// Dependency boundary: Layer 4 extension; MAY import pkg/core/... only; MUST NOT import other pkg/ext/* or internal/*.
package context
