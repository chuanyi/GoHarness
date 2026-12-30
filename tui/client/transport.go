// Package client is the TUI's host-facing state layer: a Transport over the
// typert wire contract (the same RPC methods, streams and $events the Web
// front-end uses) plus reducers that fold follow frames into a
// render-ready conversation. It has no terminal dependency so every
// reducer is unit-testable.
package client

import (
	"encoding/json"
	"fmt"
)

// RemoteError is a closed RPC failure from the host (dsh RpcError subset).
type RemoteError struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

func (e *RemoteError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// StreamItem is one delivery on an open stream: a value, or the terminal
// end (Err set when the stream failed).
type StreamItem struct {
	Value json.RawMessage
	End   bool
	Err   *RemoteError
}

// Stream is one open stream-mode Remote.
type Stream interface {
	Items() <-chan StreamItem
	Close()
}

// EventFrame is one $events frame: an `emit` broadcast or a `waterfall`
// ask that expects an Answer.
type EventFrame struct {
	Type    string            `json:"type"`
	Event   string            `json:"event"`
	EventID string            `json:"eventId,omitempty"`
	AgentID string            `json:"agentId,omitempty"`
	Args    []json.RawMessage `json:"args,omitempty"`
	Request json.RawMessage   `json:"request,omitempty"`
}

// Transport reaches the host. The in-process implementation calls the
// typert gateway directly; a WebSocket one can attach to `serve`.
type Transport interface {
	// Call runs one unary method; out (may be nil) receives the result.
	Call(method string, req, out any) error
	// Open starts one stream-mode Remote.
	Open(endpoint string, req any) (Stream, error)
	// Events subscribes to the $events feed (emit + waterfall frames).
	Events() (<-chan EventFrame, func(), error)
	// Answer resolves one waterfall ask with a result value.
	Answer(eventID string, value any) error
	// Has reports whether the host serves a method or stream endpoint.
	Has(method string) bool
}
