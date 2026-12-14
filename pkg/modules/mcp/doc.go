// Package mcp provides the pure-Go MCP Host (stdio and Streamable HTTP) with
// fixed search_tools/call_mcp_tool entrypoints and target-level side-effect resolution.
//
// Dependency boundary: Layer 4 module; MAY import pkg/core/... only; MUST NOT import pkg/tools, other pkg/modules/*, or internal/*.
package mcp
