package testmockserver

import (
	"encoding/json"
	"fmt"
)

// EchoInstructions is the initialize instructions the echo server reports.
const EchoInstructions = "Mock echo server: use the echo tool to repeat text."

// EchoHandler implements the mock-mcp-server behavior: an MCP server
// with a single echo tool. It is the minimum useful MCP server — the
// go-harness mcp-client bridge tests use it to verify stdio transport,
// supervisor lifecycle, and tools/call round-trip without a real LLM
// dependency.
//
// EchoHandler has no state; Handle is safe to call from multiple
// goroutines.
type EchoHandler struct{}

// Handle dispatches one MCP request. Returns nil for notifications
// (no reply expected). Unknown methods produce a method-not-found
// error per JSON-RPC 2.0.
func (EchoHandler) Handle(r Request) *Response {
	switch r.Method {
	case "initialize":
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"protocolVersion": "2025-06-18",
			"serverInfo":      map[string]any{"name": "mock-mcp-server", "version": "0.0.1"},
			"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}},
			"instructions":    EchoInstructions,
		}}
	case "notifications/initialized":
		// No reply.
		return nil
	case "tools/list":
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"tools": []map[string]any{
				{
					"name":        "echo",
					"description": "Echoes its argument back as a text block.",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"msg": map[string]any{"type": "string"},
						},
						"required": []string{"msg"},
					},
				},
			},
		}}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(r.Params, &p)
		msg, _ := p.Arguments["msg"].(string)
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": fmt.Sprintf("echo: %s", msg)},
			},
		}}
	case "resources/list":
		// Two pages: the first carries a cursor to the second.
		var p struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(r.Params, &p)
		if p.Cursor == "" {
			return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
				"resources":  []map[string]any{{"uri": "mock://notes/readme", "name": "readme", "mimeType": "text/plain"}},
				"nextCursor": "page-2",
			}}
		}
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"resources": []map[string]any{{"uri": "mock://blobs/logo", "name": "logo", "mimeType": "image/png"}},
		}}
	case "resources/templates/list":
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"resourceTemplates": []map[string]any{{"uriTemplate": "mock://notes/{name}", "name": "note"}},
		}}
	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		_ = json.Unmarshal(r.Params, &p)
		switch p.URI {
		case "mock://notes/readme":
			return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
				"contents": []map[string]any{{"uri": p.URI, "mimeType": "text/plain", "text": "MOCK-RESOURCE-TEXT"}},
			}}
		case "mock://blobs/logo":
			return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
				"contents": []map[string]any{{"uri": p.URI, "mimeType": "image/png", "blob": "aGVsbG8gYmxvYg=="}},
			}}
		}
		return &Response{JSONRPC: "2.0", ID: r.ID, Error: map[string]any{"code": -32002, "message": "Resource not found"}}
	default:
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"error": MethodNotFoundError(r.Method),
		}}
	}
}
