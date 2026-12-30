package typertgateway

// In-process client seam: the TUI (tui/client inproc transport) drives the
// same registered RPC methods and stream handlers the browser reaches over
// HTTP / remote.mux, without the HTTP envelope. Trust fencing does not
// apply — the caller is the host process itself.

import (
	"encoding/json"
	"fmt"
)

// Invoke runs one registered unary method with a raw JSON payload and
// returns the JSON-encoded result value — nil when the handler returned
// OmitValue (dsh `undefined`). A BinaryResult's attachments are dropped
// (only its value is returned).
func (g *Gateway) Invoke(method string, payload json.RawMessage) (json.RawMessage, *RpcError) {
	g.mu.RLock()
	h, ok := g.methods[method]
	g.mu.RUnlock()
	if !ok {
		return nil, InvocationUnavailable(method)
	}
	value, rpcErr := h(g.ctx, payload)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if br, ok := value.(BinaryResult); ok {
		value = br.Value
	}
	if _, omit := value.(omitValue); omit {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, RpcErr(CodeInternal, err.Error(), nil)
	}
	return raw, nil
}

// OpenStream runs one registered stream handler in its own goroutine.
// Each item is JSON-encoded and handed to item; when the handler ends
// (returns, or reports a terminal error) end is called once with the
// terminal error (nil for a clean end). Closing abort cancels the
// stream. Returns an error when no handler is registered.
func (g *Gateway) OpenStream(endpoint string, payload json.RawMessage, abort <-chan struct{}, item func(json.RawMessage), end func(*RpcError)) error {
	h, ok := g.LookupStream(endpoint)
	if !ok {
		return fmt.Errorf("typert-gateway: no stream handler for %q", endpoint)
	}
	go func() {
		var terminal *RpcError
		h(payload, abort, func(value any) error {
			if t, ok := value.(streamTerminal); ok {
				terminal = t.err
				return nil
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return err
			}
			item(raw)
			return nil
		})
		end(terminal)
	}()
	return nil
}
