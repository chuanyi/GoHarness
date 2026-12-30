// typert-gateway envelope: the four-quadrant RpcMessage union used by both
// the legacy RpcMethod HTTP transport (POST /api/<method>) and the legacy
// downlink server-request envelopes (/api/events.mux, /api/events.host).
//
// Wire contract (dsh api/rpc.ts, byte-for-byte):
//
//   - four-quadrant JSON envelope: client-request → POST /api/<method>,
//     server-response (HTTP 200, ok:true|false), server-request (downlink
//     push), client-response → POST /api/respond;
//   - business errors are ALWAYS HTTP 200 + ok:false with a closed error
//     code union; HTTP status expresses carrier problems only (400 non-JSON
//     body, 404 unknown path, 500 handler crash);
//   - trust fence (dsh api-request-trust.ts): loopback/trusted Host header
//     required; privileged methods pinned to loopback.
//
// Aligned with the dsh envelope — keep wire compatibility even after the
// Typert registry takes over (Step 6+). Controllers import this package
// only for the message types and error codes.
package typertgateway

import (
	"encoding/json"
	"net/http"
	"strings"

	"gocordis/cordis"
)

// Handler processes one unary method; it returns the RpcResult payload.
// Controllers provide Handlers via Gateway.Register(method, h).
type Handler func(ctx *cordis.Context, payload json.RawMessage) (any, *RpcError)

// Envelope message types (dsh RpcMessage union).
const (
	MsgClientRequest  = "client-request"
	MsgServerResponse = "server-response"
	MsgServerRequest  = "server-request"
	MsgClientResponse = "client-response"
)

// RpcMessage is the four-quadrant envelope.
type RpcMessage struct {
	Type    string          `json:"type"`
	RpcID   string          `json:"rpcId"`
	Method  string          `json:"method,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Result  *RpcResult      `json:"result,omitempty"`
}

// RpcResult is the ok/value|error union (dsh RpcResult).
type RpcResult struct {
	OK    bool            `json:"ok"`
	Value json.RawMessage `json:"value,omitempty"`
	Error *RpcError       `json:"error,omitempty"`
}

// RpcError is one closed error code (dsh RpcError subset). The client's zod
// requires `details` to ALWAYS be an object — omitting it breaks the whole
// RpcResult union validation.
type RpcError struct {
	Code    string          `json:"code"`
	Message string          `json:"message,omitempty"`
	Details json.RawMessage `json:"details"`
}

// Error codes — the dsh v0.1.7 Remote failure vocabulary
// (RemoteErrorDetailsMap: typert-protocol base codes, gateway
// remote-error-codes.ts, and each controller's domain codes). The 0.1.7
// client decodes `code` as a plain string, but browser plugins branch on
// exact codes (session/writer-held, gateway/invocation-unavailable,
// session/steer-unavailable, …), so every emitted code must be the dsh
// spelling.
const (
	// CodeBadRequest is owner-side business validation refusing a request.
	CodeBadRequest = "gateway/bad-request"
	// CodeInternal is a carrier, dispatch, or unclassified Host failure.
	CodeInternal = "gateway/internal"
	// CodeCancelled is a call canceled by the carrier signal or backend.
	CodeCancelled = "gateway/cancelled" //nolint:misspell // dsh wire code
	// CodeInvocationUnavailable is "no active Remote method exports this
	// endpoint" (details {endpoint}); browser plugins treat it as
	// "capability absent" and degrade.
	CodeInvocationUnavailable = "gateway/invocation-unavailable"
	CodeSessionNotFound       = "session/not-found"
	// CodeSessionWriterHeld signals that a writer already owns the
	// session's durable write path (dsh rejectCreation /
	// SessionAlreadyOwnedError), details {sessionId}.
	CodeSessionWriterHeld = "session/writer-held"
	// CodeForbidden is the go-harness trust fence (dsh rejects at the
	// HTTP upgrade instead of with an RPC failure).
	CodeForbidden = "forbidden"
)

// omitValue is the handler return sentinel for "no value on the wire": the
// result omits the value key entirely (dsh undefined), unlike nil which
// marshals as JSON null — a strict `T | undefined` result codec rejects null.
type omitValue struct{}

// OmitValue is the exported omitValue sentinel: return it from a unary
// handler whose dsh method resolves to `undefined` (e.g. goals/get with no
// current goal).
var OmitValue any = omitValue{}

// okValue / errResult build RpcResults.
func okValue(v any) RpcResult {
	if _, omit := v.(omitValue); omit {
		return RpcResult{OK: true}
	}
	raw, _ := json.Marshal(v)
	return RpcResult{OK: true, Value: raw}
}

func errResult(code, msg string) RpcResult {
	return RpcResult{OK: false, Error: NewRpcError(code, msg)}
}

// NewRpcError builds a wire-valid error (details always an object).
func NewRpcError(code, msg string) *RpcError {
	return rpcErr(code, msg, nil)
}

// RpcErr is the exported alias for rpcErr so controllers can build wire
// errors with per-code details without importing the lowercase helper.
func RpcErr(code, msg string, details map[string]any) *RpcError {
	return rpcErr(code, msg, details)
}

// rpcErr builds a wire-valid error with per-code details (the client's
// closed union REQUIRES specific fields per code — e.g. session-not-found
// must carry {sessionId} — a shape mismatch rejects the whole envelope).
func rpcErr(code, msg string, details map[string]any) *RpcError {
	if details == nil {
		details = map[string]any{}
	}
	raw, err := json.Marshal(details)
	if err != nil {
		raw = json.RawMessage(`{}`)
	}
	return &RpcError{Code: code, Message: msg, Details: raw}
}

// InvocationUnavailable is the dsh gateway failure for an endpoint no
// active Remote method exports (details {endpoint} in canonical
// `<namespace>/<method>` form).
func InvocationUnavailable(method string) *RpcError {
	endpoint := canonicalEndpoint(method)
	return rpcErr(CodeInvocationUnavailable, "no active Remote method exports this endpoint: "+endpoint,
		map[string]any{"endpoint": endpoint})
}

// canonicalEndpoint turns a dotted wire alias (`session.create`) into the
// canonical `<namespace>/<method>` endpoint dsh failure details carry.
func canonicalEndpoint(method string) string {
	if strings.Contains(method, "/") {
		return method
	}
	return strings.Replace(method, ".", "/", 1)
}

// MarshalJSON guarantees details is always an object on the wire — the
// client's zod rejects a missing/null details.
func (e *RpcError) MarshalJSON() ([]byte, error) {
	type wire RpcError
	w := wire(*e)
	if w.Details == nil {
		w.Details = json.RawMessage(`{}`)
	}
	return json.Marshal(w)
}

// writeReceipt writes the bare RpcReceipt body for POST /api/respond (dsh
// contract: {accepted:true} | {accepted:false, reason:'not-pending'|
// 'bad-response'} — no envelope, the client parses the body directly).
func writeReceipt(w http.ResponseWriter, accepted bool, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if accepted {
		_, _ = w.Write([]byte(`{"accepted":true}`))
		return
	}
	raw, _ := json.Marshal(map[string]any{"accepted": false, "reason": reason})
	_, _ = w.Write(raw)
}
