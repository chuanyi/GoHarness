package typertgateway

// Tests for the typed envelope dispatcher (Phase 2 #5 — see
// docs/testing.md §4.3). The dispatcher is the framework-
// level envelope decoder; a regression here would silently break every
// handler that opts in via gateway.RegisterTyped[T]. These tests are the
// <100ms floor — wirecheck-phase1.mjs covers the end-to-end typed remote
// path; this file pins the dispatcher semantics themselves.

import (
	"encoding/json"
	"strings"
	"testing"

	"gocordis/cordis"
)

type probeReq struct {
	SessionID string `json:"sessionId"`
	Workspace string `json:"workspaceId"`
	Cwd       string `json:"cwd"`
}

func TestDecodeEnvelope_TypedRemoteArgsRequest(t *testing.T) {
	// The new client-connection emits typed remote calls as
	// `{args:{request:{...}}}`. This must land in the typed struct.
	payload := json.RawMessage(`{"args":{"request":{"sessionId":"s-1","workspaceId":"ws-1","cwd":"/tmp"}}}`)
	var got probeReq
	if err := DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.SessionID != "s-1" || got.Workspace != "ws-1" || got.Cwd != "/tmp" {
		t.Fatalf("decode mismatch: %+v", got)
	}
}

func TestDecodeEnvelope_TopLevelFallback(t *testing.T) {
	// Legacy callsites and CLI tests emit a top-level struct.
	// The dispatcher must accept that shape without an args wrapper.
	payload := json.RawMessage(`{"sessionId":"s-2","workspaceId":"ws-2"}`)
	var got probeReq
	if err := DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.SessionID != "s-2" || got.Workspace != "ws-2" {
		t.Fatalf("decode mismatch: %+v", got)
	}
}

func TestDecodeEnvelope_TypedRemoteFlatArgs(t *testing.T) {
	// Typed-remote "flat args" shape: each param's wire key lives directly
	// under `args` (no `request` wrapper). directoryPicker.list emits this
	// — discovered when directory-picker-browse landed and every typed-
	// remote call returned `Path == ""`. Args.request is absent, so the
	// flat-args branch (Shape 2) must win and populate the field.
	payload := json.RawMessage(`{"args":{"cwd":"/srv","sessionId":"s-flat"}}`)
	var got probeReq
	if err := DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("flat-args shape decode failed: %v", err)
	}
	if got.SessionID != "s-flat" || got.Cwd != "/srv" {
		t.Fatalf("decode mismatch: %+v", got)
	}
}

func TestDecodeEnvelope_ArgsRequestWithFlatSibling(t *testing.T) {
	// Real terminal/create wire shape (captured 2026-09-24 via a live
	// browser run): one param (agentId) is flat under `args`, the rest
	// (id/cols/rows/shellPath) are grouped under `args.request` — mirrors
	// terminalCreateReq (host/typert/controllers/terminal-controller/types.go).
	// Before this fix, only `args.request`'s fields decoded — AgentID
	// silently stayed "" (no error), so the terminal got filed under
	// owner("") instead of the real session, and terminal/retain +
	// terminal/follow (correctly keyed by the real session id)
	// immediately reported "Terminal no longer exists in this Session"
	// — surfaced to the user as "终端画面传输异常，请重新连接" (invalidOutput).
	type mixedReq struct {
		AgentID string `json:"agentId"`
		ID      string `json:"id"`
		Cols    int    `json:"cols"`
		Rows    int    `json:"rows"`
	}
	payload := json.RawMessage(`{"args":{"agentId":"web-123","request":{"id":"t-1","cols":80,"rows":24}}}`)
	var got mixedReq
	if err := DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.AgentID != "web-123" || got.ID != "t-1" || got.Cols != 80 || got.Rows != 24 {
		t.Fatalf("decode mismatch (flat sibling dropped): %+v", got)
	}
}

func TestDecodeEnvelope_EmptyPayload(t *testing.T) {
	// A zero-byte payload is a valid no-op (zero-value T).
	var got probeReq
	if err := DecodeEnvelope(nil, &got); err != nil {
		t.Fatalf("unexpected error on nil payload: %v", err)
	}
	if got != (probeReq{}) {
		t.Fatalf("expected zero value, got %+v", got)
	}
}

func TestDecodeEnvelope_InvalidJSON(t *testing.T) {
	// Garbage payload: the dispatcher surfaces the error so the wrapped
	// handler returns RpcErr(CodeBadRequest).
	payload := json.RawMessage(`{not json`)
	var got probeReq
	if err := DecodeEnvelope(payload, &got); err == nil {
		t.Fatalf("expected error on invalid JSON")
	}
}

func TestDecodeEnvelope_ArgsRequestTypeMismatchFallsBackToTopLevel(t *testing.T) {
	// args.request is well-formed JSON but its sessionId type is wrong
	// (number instead of string). The args.request branch fails with a
	// type error; the dispatcher then tries the top-level branch which
	// succeeds with the legacy shape.
	payload := json.RawMessage(`{"args":{"request":{"sessionId":123}},"sessionId":"s-3"}`)
	var got probeReq
	if err := DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.SessionID != "s-3" {
		t.Fatalf("top-level fallback did not kick in: %+v", got)
	}
}

func TestDecodeEnvelope_NeitherBranchDecodesFails(t *testing.T) {
	// args.request is present but its sessionId type is wrong, AND the
	// top-level shape also has a type error. Both branches fail; the
	// dispatcher surfaces the args.request error so the caller sees a
	// meaningful diagnostic (the args.request path is the preferred one).
	payload := json.RawMessage(`{"args":{"request":{"sessionId":123}},"sessionId":456}`)
	var got probeReq
	err := DecodeEnvelope(payload, &got)
	if err == nil {
		t.Fatalf("expected error when neither branch decodes")
	}
	if !strings.Contains(err.Error(), "cannot unmarshal") {
		t.Fatalf("expected decode error, got: %v", err)
	}
}

// agentPresetsReadReq mirrors the wire shape dsh emits for
// `agentPresets.read`: a flat preset id under `args.agentPreset`.
// Locking this here prevents a regression to the original bug —
// `agentPresets.read` once typed its target as a nested struct
// (matching dsh's internal AgentPresetIdentity record). The JS bridge
// emits a flat string and DecodeEnvelope's top-level fallback
// silently zeroed the nested struct, surfacing at the handler as the
// misleading "agentPreset.id is required" error. If this test ever
// breaks, the handler is going back to silently swallowing real
// reads. Keep in sync with `agentPresetsReadReq` in
// host/typert/controllers/session-controller/methods.go.
func TestDecodeEnvelope_AgentPresetsReadFlatString(t *testing.T) {
	type agentPresetsReadReq struct {
		AgentPreset string `json:"agentPreset"`
	}
	payload := json.RawMessage(`{"args":{"agentPreset":"standard"}}`)
	var got agentPresetsReadReq
	if err := DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("flat-string agentPresets.read decode failed: %v", err)
	}
	if got.AgentPreset != "standard" {
		t.Fatalf("decode mismatch: %+v", got)
	}
}

func TestRegisterTyped_HandlerReceivesDecodedStruct(t *testing.T) {
	// End-to-end: RegisterTyped[T] installs a handler whose argument is
	// the decoded struct (no envelope work in the handler body).
	g := New(nil, nil)
	RegisterTyped[probeReq](g, "test.method", func(_ *cordis.Context, req probeReq) (any, *RpcError) {
		if req.SessionID != "s-9" || req.Workspace != "ws-9" {
			t.Fatalf("handler saw wrong struct: %+v", req)
		}
		return map[string]any{"echo": req.SessionID}, nil
	})

	// args.request envelope
	payload := json.RawMessage(`{"args":{"request":{"sessionId":"s-9","workspaceId":"ws-9"}}}`)
	h := g.methods["test.method"]
	if h == nil {
		t.Fatalf("handler not registered")
	}
	value, rpcErr := h(nil, payload)
	if rpcErr != nil {
		t.Fatalf("unexpected rpc error: %+v", rpcErr)
	}
	got, ok := value.(map[string]any)
	if !ok || got["echo"] != "s-9" {
		t.Fatalf("handler returned wrong value: %+v", value)
	}
}

func TestRegisterTyped_BadPayloadSurfacesBadRequest(t *testing.T) {
	// DecodeEnvelope failure must surface as RpcErr(CodeBadRequest), not a
	// 500 — the framework contract is "decode failure == caller-visible
	// wire error", which the client renders as a normal failure to the
	// user.
	g := New(nil, nil)
	RegisterTyped[probeReq](g, "test.bad", func(_ *cordis.Context, req probeReq) (any, *RpcError) {
		t.Fatalf("handler should not run when decode fails")
		return nil, nil
	})
	h := g.methods["test.bad"]
	value, rpcErr := h(nil, json.RawMessage(`{not json`))
	if value != nil {
		t.Fatalf("expected nil value on decode failure, got %+v", value)
	}
	if rpcErr == nil || rpcErr.Code != CodeBadRequest {
		t.Fatalf("expected CodeBadRequest, got %+v", rpcErr)
	}
}

type specScope struct {
	AgentID string `json:"agentId"`
}

type SpecInner struct {
	Provider string `json:"provider"`
	APIKey   string `json:"apiKey,omitempty"`
}

type specReq struct {
	specScope
	SpecInner
	Named  SpecInner `json:"named"`
	Hidden string    `json:"-"`
	Ref    string    `json:"ref"`
}

// Embedded structs contribute their fields in place (encoding/json
// promotion), whether or not the embedded type is exported; a tagged struct
// field stays one name. The wire-diff contract dump reads this list.
func TestJSONTagFieldsPromotesEmbeddedStructs(t *testing.T) {
	got := strings.Join(jsonTagFields[specReq](), ",")
	if want := "agentId,provider,apiKey,named,ref"; got != want {
		t.Fatalf("jsonTagFields = %s, want %s", got, want)
	}
}
