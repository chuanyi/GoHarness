package testmockserver

import (
	"encoding/json"
	"testing"
)

// TestEchoHandler_Initialize asserts the initialize handshake returns
// protocolVersion + serverInfo + capabilities per MCP 2025-06-18.
func TestEchoHandler_Initialize(t *testing.T) {
	h := EchoHandler{}
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 1, Method: "initialize"})
	if resp == nil {
		t.Fatal("initialize must produce a response")
	}
	if resp.ID != 1 {
		t.Errorf("ID = %d, want 1", resp.ID)
	}
	result, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("Result type = %T, want map", resp.Result)
	}
	if result["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want 2025-06-18", result["protocolVersion"])
	}
	serverInfo, ok := result["serverInfo"].(map[string]any)
	if !ok {
		t.Fatalf("serverInfo type = %T, want map", result["serverInfo"])
	}
	if serverInfo["name"] != "mock-mcp-server" {
		t.Errorf("serverInfo.name = %v, want mock-mcp-server", serverInfo["name"])
	}
}

// TestEchoHandler_InitializedNotification covers the notifications/initialized
// path: no reply expected (the harness doesn't send a follow-up frame).
func TestEchoHandler_InitializedNotification(t *testing.T) {
	h := EchoHandler{}
	resp := h.Handle(Request{JSONRPC: "2.0", Method: "notifications/initialized"})
	if resp != nil {
		t.Errorf("notifications/initialized must produce nil reply, got %+v", resp)
	}
}

// TestEchoHandler_ToolsList asserts the single-tool surface.
func TestEchoHandler_ToolsList(t *testing.T) {
	h := EchoHandler{}
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 2, Method: "tools/list"})
	if resp == nil || resp.Result == nil {
		t.Fatal("tools/list must produce a result")
	}
	result := resp.Result.(map[string]any)
	tools, ok := result["tools"].([]map[string]any)
	if !ok {
		t.Fatalf("tools type = %T, want []map", result["tools"])
	}
	if len(tools) != 1 || tools[0]["name"] != "echo" {
		t.Errorf("tools = %v, want single echo tool", tools)
	}
}

// TestEchoHandler_ToolsCall verifies the echo round-trip.
func TestEchoHandler_ToolsCall(t *testing.T) {
	h := EchoHandler{}
	params, _ := json.Marshal(map[string]any{
		"name":      "echo",
		"arguments": map[string]any{"msg": "hello"},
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
	if content[0]["type"] != "text" || content[0]["text"] != "echo: hello" {
		t.Errorf("content[0] = %v, want text \"echo: hello\"", content[0])
	}
}

// TestEchoHandler_UnknownMethod covers the JSON-RPC method-not-found error.
func TestEchoHandler_UnknownMethod(t *testing.T) {
	h := EchoHandler{}
	resp := h.Handle(Request{JSONRPC: "2.0", ID: 4, Method: "frobnicate"})
	if resp == nil {
		t.Fatal("unknown method must produce a response")
	}
	result := resp.Result.(map[string]any)
	errObj, ok := result["error"].(map[string]any)
	if !ok {
		t.Fatalf("error type = %T, want map", result["error"])
	}
	if errObj["code"].(int) != -32601 {
		t.Errorf("error.code = %v, want -32601", errObj["code"])
	}
}
