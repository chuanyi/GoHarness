// typert-gateway stream registration: controllers call RegisterStream to
// declare a stream-mode Remote endpoint (dsh StreamRemote). handleOpen in
// stream.go consults the registry before falling back to remote-not-found.
//
// Step 5 prerequisite of the P0-1 Typert spine migration.
package typertgateway

import (
	"encoding/json"
)

// StreamHandlerFn is the controller-side registration for one stream-mode
// Remote endpoint (dsh StreamRemote).
//
//   - payload is the {type:"open",...} frame's payload (already unmarshalled
//     to the controller's expected shape by the caller's own JSON parse).
//   - abort closes when the browser cancels the stream OR the WS connection
//     drops. The handler MUST select on it to honor cancellation.
//   - write pushes one item frame value. The handler should pre-marshal
//     maps / structs; the gateway handles the {type:"item", streamId, value}
//     envelope.
type StreamHandlerFn func(payload json.RawMessage, abort <-chan struct{}, write func(value any) error)

// RegisterStream associates one endpoint string with a StreamHandlerFn.
// Both `endpoint` and `/endpoint` are stored as aliases so callers can
// register either form (the browser sends them as it sees fit).
//
// Streams are registered against the Gateway instance — multiple
// gateways (tests) can carry independent registrations.
func (g *Gateway) RegisterStream(endpoint string, h StreamHandlerFn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.streamHandlers == nil {
		g.streamHandlers = map[string]StreamHandlerFn{}
	}
	g.streamHandlers[endpoint] = h
	if slash, ok := withLeadingSlash(endpoint); ok {
		g.streamHandlers[slash] = h
	}
	if noSlash, ok := withoutLeadingSlash(endpoint); ok {
		g.streamHandlers[noSlash] = h
	}
}

// RegisterTypedStream is the typed-aware variant of RegisterStream. It
// records the JSON-tag parameter field names of T alongside the endpoint
// so the contract_dump build-tag test can emit a parameters:[] list for
// stream-mode endpoints (parity with unary RegisterTyped[T]).
//
// Phase B.2 boundary-management fix: stream handlers previously had no
// contract representation at all — wire-diff.mjs reported them as
// "missing-on-go=address,maxMessages,assistantStream" for session/follow
// and "missing-on-go=workspaceFileScopeId" for workspaceFiles/changes.
func RegisterTypedStream[T any](g *Gateway, endpoint string, h StreamHandlerFn) {
	g.RegisterStream(endpoint, h)
	g.recordMethodSpec(endpoint, jsonTagFields[T]())
}

// StreamHandlerE is a stream handler with a terminal outcome: returning
// nil ends the stream with an `end` frame, returning an error ends it with
// an `error` frame (dsh: a stream Remote method that returns / throws).
// Plain StreamHandlerFn streams send neither when they return — they only
// stop on cancellation.
type StreamHandlerE func(payload json.RawMessage, abort <-chan struct{}, write func(value any) error) *RpcError

// streamTerminal is the sentinel a StreamHandlerE wrapper writes after its
// handler returns; handleOpen turns it into the `end` / `error` frame.
type streamTerminal struct{ err *RpcError }

// RegisterTypedStreamE registers a StreamHandlerE (see RegisterTypedStream).
// Nothing is sent when the handler returned because the client canceled.
func RegisterTypedStreamE[T any](g *Gateway, endpoint string, h StreamHandlerE) {
	RegisterTypedStream[T](g, endpoint, func(payload json.RawMessage, abort <-chan struct{}, write func(any) error) {
		err := h(payload, abort, write)
		select {
		case <-abort:
			return
		default:
		}
		_ = write(streamTerminal{err: err})
	})
}

// withLeadingSlash returns the endpoint with a single leading "/".
func withLeadingSlash(s string) (string, bool) {
	if len(s) == 0 || s[0] == '/' {
		return "", false
	}
	return "/" + s, true
}

// withoutLeadingSlash returns the endpoint without any leading "/".
func withoutLeadingSlash(s string) (string, bool) {
	if len(s) == 0 || s[0] != '/' {
		return "", false
	}
	return s[1:], true
}
