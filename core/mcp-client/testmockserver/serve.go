package testmockserver

import (
	"bufio"
	"encoding/json"
	"io"
)

// MCPHandler is the interface both EchoHandler and MinimaxHandler
// implement. Serve uses it to dispatch inbound frames.
type MCPHandler interface {
	Handle(Request) *Response
}

// Serve runs the JSON-RPC stdio loop on the given reader/writer pair.
// Each line on r is a JSON object; Serve parses, dispatches via
// h.Handle, and writes any non-nil Response to w followed by a
// newline. Returns when r is closed or a write fails.
//
// The contract mirrors what the MCP 2025-06-18 stdio transport
// expects: one JSON object per line, no framing characters, no
// keep-alive.
func Serve(r io.Reader, w io.Writer, h MCPHandler) error {
	in := bufio.NewScanner(r)
	in.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	out := bufio.NewWriter(w)
	defer func() { _ = out.Flush() }()

	for in.Scan() {
		var req Request
		if err := json.Unmarshal(in.Bytes(), &req); err != nil {
			continue
		}
		resp := h.Handle(req)
		if resp == nil {
			continue
		}
		b, err := json.Marshal(resp)
		if err != nil {
			continue
		}
		if _, err := out.Write(b); err != nil {
			return err
		}
		if err := out.WriteByte('\n'); err != nil {
			return err
		}
		if err := out.Flush(); err != nil {
			return err
		}
	}
	return in.Err()
}
