// mock-mcp-server is a minimal MCP server for testing the
// go-harness mcp-client bridge. It responds to:
//
//   - initialize              (with protocolVersion + serverInfo)
//   - tools/list              (returns one tool: "echo")
//   - tools/call              (echoes args as a text block)
//
// Wire format: JSON-RPC 2.0 over stdio, newline-delimited.
//
// The response logic lives in core/mcp-client/testmockserver.EchoHandler
// so L1 tests can drive it without spawning this binary. The main
// here is the integration boundary — the only thing that actually
// exercises the stdio transport.
package main

import (
	"os"

	"go-harness/core/mcp-client/testmockserver"
)

func main() {
	_ = testmockserver.Serve(os.Stdin, os.Stdout, testmockserver.EchoHandler{})
}
