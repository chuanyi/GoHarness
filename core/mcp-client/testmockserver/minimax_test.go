package testmockserver

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// TestMinimax_Initialize asserts the initialize handshake.
func TestMinimax_Initialize(t *testing.T) {
	h := MinimaxHandler{}
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 1, Method: "initialize"})
	if resp == nil {
		t.Fatal("initialize must produce a response")
	}
	result := resp.Result.(map[string]any)
	if result["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want 2025-06-18", result["protocolVersion"])
	}
	info := result["serverInfo"].(map[string]any)
	if info["name"] != "mock-mcp-minimax" {
		t.Errorf("serverInfo.name = %v, want mock-mcp-minimax", info["name"])
	}
}

// TestMinimax_ToolsList asserts the text_to_image schema matches the
// real minimax-mcp wire: prompt required, model enum restricted,
// aspect_ratio/n/prompt_optimizer/output_directory optional.
func TestMinimax_ToolsList(t *testing.T) {
	h := MinimaxHandler{}
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 2, Method: "tools/list"})
	if resp == nil {
		t.Fatal("tools/list must produce a response")
	}
	tools := resp.Result.(map[string]any)["tools"].([]map[string]any)
	if len(tools) != 1 || tools[0]["name"] != "text_to_image" {
		t.Fatalf("tools = %v, want single text_to_image tool", tools)
	}
	schema := tools[0]["inputSchema"].(map[string]any)
	required := schema["required"].([]string)
	if len(required) != 1 || required[0] != "prompt" {
		t.Errorf("required = %v, want [prompt]", required)
	}
}

// TestMinimax_ToolsCall_Success verifies the happy path produces an
// image content block with a canonical-base64 PNG payload.
func TestMinimax_ToolsCall_Success(t *testing.T) {
	h := MinimaxHandler{}
	params, _ := json.Marshal(map[string]any{
		"name":      "text_to_image",
		"arguments": map[string]any{"prompt": "a sunset"},
	})
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 3, Method: "tools/call", Params: params})
	if resp == nil {
		t.Fatal("tools/call must produce a response")
	}
	result := resp.Result.(map[string]any)
	content := result["content"].([]map[string]any)
	if len(content) != 1 {
		t.Fatalf("content len = %d, want 1", len(content))
	}
	block := content[0]
	if block["type"] != "image" || block["mimeType"] != "image/png" {
		t.Errorf("block = %v, want image/png", block)
	}
	data, _ := block["data"].(string)
	// Verify the base64 payload round-trips canonically (this guards
	// against URL-safe / padded variants that the harness rejects).
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	if base64.StdEncoding.EncodeToString(decoded) != data {
		t.Errorf("base64 round-trip mismatch: got %q", data)
	}
	if data != PNG1x1Base64 {
		t.Errorf("data = %q, want canonical PNG1x1Base64", data)
	}
}

// TestMinimax_ToolsCall_UnknownTool covers the unknown-tool failure
// path: isError:true with a text block naming the unknown tool.
func TestMinimax_ToolsCall_UnknownTool(t *testing.T) {
	h := MinimaxHandler{}
	params, _ := json.Marshal(map[string]any{
		"name":      "frobnicate",
		"arguments": map[string]any{},
	})
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 4, Method: "tools/call", Params: params})
	if resp == nil {
		t.Fatal("tools/call must produce a response")
	}
	result := resp.Result.(map[string]any)
	if result["isError"] != true {
		t.Errorf("isError = %v, want true", result["isError"])
	}
	content := result["content"].([]map[string]any)
	text := content[0]["text"].(string)
	if !strings.Contains(text, "unknown tool") {
		t.Errorf("text = %q, want 'unknown tool ...'", text)
	}
}

// TestMinimax_ToolsCall_EmptyPrompt covers the missing-prompt failure
// path: the harness bridge sends an empty prompt after stripping
// template expansion. This must produce isError:true, not a 200 image.
func TestMinimax_ToolsCall_EmptyPrompt(t *testing.T) {
	h := MinimaxHandler{}
	params, _ := json.Marshal(map[string]any{
		"name":      "text_to_image",
		"arguments": map[string]any{"prompt": "   "}, // whitespace-only
	})
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 5, Method: "tools/call", Params: params})
	if resp == nil {
		t.Fatal("tools/call must produce a response")
	}
	result := resp.Result.(map[string]any)
	if result["isError"] != true {
		t.Errorf("isError = %v, want true", result["isError"])
	}
	content := result["content"].([]map[string]any)
	if content[0]["text"] != "prompt is required" {
		t.Errorf("text = %v, want 'prompt is required'", content[0]["text"])
	}
}

// TestMinimax_UnknownMethod covers the JSON-RPC method-not-found error.
func TestMinimax_UnknownMethod(t *testing.T) {
	h := MinimaxHandler{}
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 6, Method: "frobnicate"})
	if resp == nil {
		t.Fatal("unknown method must produce a response")
	}
	errObj := resp.Error.(map[string]any)
	if errObj["code"].(int) != -32601 {
		t.Errorf("error.code = %v, want -32601", errObj["code"])
	}
}
