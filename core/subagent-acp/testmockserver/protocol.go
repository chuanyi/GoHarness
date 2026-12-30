package testmockserver

import "encoding/json"

// Request is one inbound JSON-RPC frame from the client.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is one outbound reply frame.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is a JSON-RPC error object.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Notification is a server-pushed frame with no ID (the client does
// not reply).
type Notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

// Outcome is what Handle returns: any notifications to push, the
// response to send (if any), and a Done flag (true means the
// handler should exit, used when MOCK_HANG + cancel arrives during
// a session/prompt).
type Outcome struct {
	Response      *Response
	Notifications []Notification
	Done          bool
}
