// mock-mcp-minimax is a process-local stand-in for minimax-mcp used by
// go-harness integration tests. It speaks MCP 2025-06-18 over stdio
// and advertises a single tool, text_to_image, whose tools/call
// response mirrors minimax-mcp's wire shape:
//
//   - Success: one image content block (1x1 transparent PNG, base64)
//   - Failure: isError:true + one text content block
//
// The fixture is intentionally tiny — the real value being tested is
// the go-harness MCP bridge, not the minimax server. What this mock
// proves end-to-end is that:
//
//  1. stdioTransport spawns and pipes correctly,
//  2. The supervisor's initialize + tools/list + tools/call round-trip
//     produces the expected public tool name on the harness side,
//  3. The image content block survives canonical-base64 admission
//     (projectImages puts it into the attachment store).
//
// The response logic lives in core/mcp-client/testmockserver.MinimaxHandler;
// this main is just the I/O integration boundary.
package main

import (
	"os"

	"go-harness/core/mcp-client/testmockserver"
)

func main() {
	_ = testmockserver.Serve(os.Stdin, os.Stdout, testmockserver.MinimaxHandler{})
}
