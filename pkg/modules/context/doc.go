// Package context provides two-tier context compaction (Tier 1 observation masking
// + blob readback + Tier 2 anchored summary) and the compactions storage migration.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package context
