// Package testmockserver hosts the JSON-RPC handler for go-harness's
// MCP mock binaries so L1 tests can drive the handler directly without
// spawning a subprocess.
//
// The wire shape matches MCP 2025-06-18 over stdio (newline-delimited
// JSON-RPC 2.0). Each Handler is a pure function from a parsed Request
// to a Response (or nil for notifications). The cmd/mock-mcp-*
// binaries are thin wrappers that own the I/O loop and call Handle.
//
// Why a sub-package and not a file in core/mcp-client? Phase D L1
// tests are sub-millisecond when they import this package directly;
// shelling out to go run + exec costs 5-15s per test on Windows dev
// box. The binary stays as the integration boundary, but unit tests
// can cover happy path + each scripted behavior branch cheaply.
//
// See docs/testing.md §3.3 (coverage gate) for
// the threshold this package's tests must keep above.
package testmockserver
