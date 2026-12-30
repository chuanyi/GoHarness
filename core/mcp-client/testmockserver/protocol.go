package testmockserver

import "encoding/json"

// Request is one inbound JSON-RPC 2.0 frame.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is one outbound JSON-RPC 2.0 frame. Either Result or Error
// is set, never both. Notifications produce a Response with ID=0 (the
// caller is expected to drop the response on the floor).
type Response struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id,omitempty"`
	Result  any    `json:"result,omitempty"`
	Error   any    `json:"error,omitempty"`
}

// MethodNotFoundError builds a standard JSON-RPC method-not-found error.
func MethodNotFoundError(method string) map[string]any {
	return map[string]any{
		"code":    -32601,
		"message": "method not found: " + method,
	}
}
