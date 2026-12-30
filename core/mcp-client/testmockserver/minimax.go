package testmockserver

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// PNG1x1Base64 is a 1x1 transparent PNG (89 bytes) used by MinimaxHandler
// to satisfy the image content block shape that go-harness's
// canonical-base64 admission accepts.
const PNG1x1Base64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNgAAIAAAUAAen6lJgAAAAASUVORK5CYII="

// MinimaxHandler implements the mock-mcp-minimax behavior: an MCP server
// with a single text_to_image tool. The wire shape mirrors real
// minimax-mcp's success/failure shapes so the go-harness MCP bridge
// sees identical canonical content blocks.
//
// Failure modes covered:
//   - unknown tool name → isError:true + text block
//   - missing prompt    → isError:true + "prompt is required"
//
// MinimaxHandler has no state; Handle is safe to call from multiple
// goroutines.
type MinimaxHandler struct{}

// Handle dispatches one MCP request. The fixture's image data is
// hard-coded (1x1 PNG) because the value being tested is the bridge's
// admission policy, not minimax's API.
func (MinimaxHandler) Handle(r Request) *Response {
	switch r.Method {
	case "initialize":
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"protocolVersion": "2025-06-18",
			"serverInfo": map[string]any{
				"name":    "mock-mcp-minimax",
				"version": "0.0.1",
			},
			"capabilities": map[string]any{},
		}}
	case "notifications/initialized":
		return nil
	case "tools/list":
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"tools": []map[string]any{
				{
					"name":        "text_to_image",
					"description": "Generate an image from a prompt. Returns an image content block.",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"prompt":           map[string]any{"type": "string"},
							"model":            map[string]any{"type": "string", "enum": []string{"image-01", "image-01-live"}},
							"aspect_ratio":     map[string]any{"type": "string"},
							"n":                map[string]any{"type": "integer"},
							"prompt_optimizer": map[string]any{"type": "boolean"},
							"output_directory": map[string]any{"type": "string"},
						},
						"required": []string{"prompt"},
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
		if p.Name != "text_to_image" {
			return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
				"isError": true,
				"content": []map[string]any{
					{"type": "text", "text": "unknown tool: " + p.Name},
				},
			}}
		}
		prompt, _ := p.Arguments["prompt"].(string)
		if strings.TrimSpace(prompt) == "" {
			return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
				"isError": true,
				"content": []map[string]any{
					{"type": "text", "text": "prompt is required"},
				},
			}}
		}
		// Sanity: the data we send must round-trip as canonical base64
		// (this guards against accidentally introducing URL-safe /
		// padded variants that the harness rejects).
		decoded, err := base64.StdEncoding.DecodeString(PNG1x1Base64)
		if err != nil || base64.StdEncoding.EncodeToString(decoded) != PNG1x1Base64 {
			return &Response{JSONRPC: "2.0", ID: r.ID, Error: map[string]any{
				"code": -32603, "message": "fixture corruption: " + fmt.Sprint(err),
			}}
		}
		return &Response{JSONRPC: "2.0", ID: r.ID, Result: map[string]any{
			"content": []map[string]any{
				{
					"type":     "image",
					"mimeType": "image/png",
					"data":     PNG1x1Base64,
				},
			},
		}}
	default:
		return &Response{JSONRPC: "2.0", ID: r.ID, Error: MethodNotFoundError(r.Method)}
	}
}
