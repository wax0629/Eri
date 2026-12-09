// Package mcp provides the pure-Go MCP Host (stdio and Streamable HTTP) with
// fixed search_tools/call_mcp_tool entrypoints and target-level side-effect resolution.
//
// Dependency boundary: Layer 4 extension; MAY import pkg/core/... only; MUST NOT import other pkg/ext/* or internal/*.
package mcp
