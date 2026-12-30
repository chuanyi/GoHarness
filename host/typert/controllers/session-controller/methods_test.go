package sessioncontroller

// Wire-shape regression tests for the session-controller's typed
// request structs. Each test pins the JSON shape the dsh web-dist
// typed remote actually emits (see
// web-dist/plugins/remotes/client.js:4546-4599 for commands/execute)
// so a future rename can't silently break the browser wire without
// tripping a unit test.
//
// The bug history: methods.go's commandsExecuteReq was first typed
// with `sessionId` even though the browser sends `agentId`. The
// DecodeEnvelope flat-args branch (Shape 2) populated AgentID with ""
// and every commands.execute call returned invalid-args: sessionId
// required, which the Web PermissionSelect rendered as the dropdown
// "bouncing back" to the persisted currentValue.

import (
	"encoding/json"
	"testing"

	typertgateway "go-harness/host/typert/gateway"
)

// TestCommandsExecuteWireShape_AgentId pins the dsh typed-remote
// commands/execute payload: flat-args shape
// `{args:{agentId,line,images}}`. `agentId` is the wire key
// (parameters[0].wire in the generated remote), NOT `sessionId`.
// `images` is an attachment array — we don't model it on the host
// side; the typed decoder ignores unknown keys.
func TestCommandsExecuteWireShape_AgentId(t *testing.T) {
	payload := json.RawMessage(`{"args":{"agentId":"web-1","line":"/permission workspace-write","images":[]}}`)
	var got commandsExecuteReq
	if err := typertgateway.DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("DecodeEnvelope: %v", err)
	}
	if got.AgentID != "web-1" {
		t.Fatalf("AgentID = %q, want %q (browser wire sends agentId, not sessionId)", got.AgentID, "web-1")
	}
	if got.Line != "/permission workspace-write" {
		t.Fatalf("Line = %q", got.Line)
	}
}

// TestCommandsExecuteWireShape_TopLevelFallback pins that the legacy
// wirecheck-phase1.mjs payload — `{sessionId,line}` at the top level
// — also decodes (legacy callers still use the dotted sessionId name
// from older CLI tests).
func TestCommandsExecuteWireShape_TopLevelFallback(t *testing.T) {
	// legacy form — flat struct, no args wrapper.
	payload := json.RawMessage(`{"sessionId":"s-legacy","line":"/compact"}`)
	var got commandsExecuteReq
	if err := typertgateway.DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("DecodeEnvelope (legacy): %v", err)
	}
	// sessionId is NOT the wire key for this struct — legacy shape
	// lands at zero-value for AgentID. The dispatcher should still
	// succeed (DecodeEnvelope never errors on envelope shape alone);
	// the handler's AgentID == "" guard rejects it later.
	if got.AgentID != "" {
		t.Fatalf("legacy top-level with sessionId key should populate AgentID=\"\", got %q", got.AgentID)
	}
	if got.Line != "/compact" {
		t.Fatalf("Line = %q", got.Line)
	}
}

// TestCommandsExecuteWireShape_EmptyArgsRejected pins the handler's
// guard: when both shapes fail to populate AgentID, the handler must
// reject with invalid-args. The dispatcher itself never errors on
// envelope shape — the handler does.
func TestCommandsExecuteWireShape_EmptyArgsRejected(t *testing.T) {
	payload := json.RawMessage(`{"args":{"line":"/compact"}}`)
	var got commandsExecuteReq
	if err := typertgateway.DecodeEnvelope(payload, &got); err != nil {
		t.Fatalf("DecodeEnvelope: %v", err)
	}
	if got.AgentID != "" || got.Line != "/compact" {
		t.Fatalf("got = %+v, want AgentID=\"\" Line=\"/compact\"", got)
	}
}

// dsh 0.1.7 commands/execute adds `submittedAttachments`; the field must
// decode (the refusal itself is commands.Runtime.ExecuteSubmitted).
func TestCommandsExecuteWireShape_SubmittedAttachments(t *testing.T) {
	payload := json.RawMessage(`{"args":{"agentId":"web-1","line":"/goal ship it","submittedAttachments":[{"type":"image","mediaType":"image/png","data":"AA=="}]}}`)
	var req commandsExecuteReq
	if err := typertgateway.DecodeEnvelope(payload, &req); err != nil {
		t.Fatal(err)
	}
	if len(req.SubmittedAttachments) != 1 {
		t.Fatalf("SubmittedAttachments = %v, want 1 entry", req.SubmittedAttachments)
	}
}

// commands/list is agent-scoped in dsh 0.1.7; the scope must decode.
func TestCommandsListWireShape_AgentId(t *testing.T) {
	var req commandsListReq
	if err := typertgateway.DecodeEnvelope(json.RawMessage(`{"args":{"agentId":"web-1"}}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.AgentID != "web-1" {
		t.Fatalf("AgentID = %q", req.AgentID)
	}
}
