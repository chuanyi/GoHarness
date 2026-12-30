package subagentcontroller_test

// subagents/* RPC tests (Phase B.6 boundary-management regression
// suite).
//
// Per `go-harness-subagents-wire-name-2026-09` memory: wire names use
// the dsh Typert `<namespace>/<method>` convention with the plural
// `subagents` namespace (`subagents/list`, `subagents/history`,
// `subagents/prompt`, `subagents/interruptByParent`). Interrupt's
// export is `interruptByParent` not `interrupt`.
//
// Each test exercises one handler via the in-process gateway registry;
// the subagent SubagentRuntime is provided empty so we can verify the
// graceful-degrade shapes (empty list, absent errors) without needing
// to fabricate a full runtime.

import (
	"encoding/json"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	subagentsvc "go-harness/core/subagent"
	subagentcontroller "go-harness/host/typert/controllers/subagent-controller"
	gateway "go-harness/host/typert/gateway"
)

// newHarness builds a fresh cordis context with the subagent-controller
// mounted. Returns the gateway so tests can drive handlers via
// LookupHandler. The SubagentRuntime is provided empty so handleList /
// handleHistory exercise the graceful-degrade path.
func newHarness(t *testing.T) *gateway.Gateway {
	t.Helper()
	ctx := cordis.New()
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("subagents", subagentsvc.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("agents", &agent.AgentRegistry{}, nil); err != nil {
		t.Fatal(err)
	}
	plugin, ok := loader.Resolve("subagent-controller")
	if !ok {
		t.Fatal("subagent-controller not registered")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	t.Cleanup(func() { _ = ctx.Dispose() })
	return gw
}

// call drives one unary subagents/* RPC and returns the value or
// error envelope. Mirrors the helper in workspace-files-controller/
// plugin_test.go.
func call(t *testing.T, gw *gateway.Gateway, method string, body any) (json.RawMessage, *gateway.RpcError) {
	t.Helper()
	raw, _ := json.Marshal(body)
	h, ok := gw.LookupHandler(method)
	if !ok {
		t.Fatalf("no handler for %s", method)
	}
	val, rpcErr := h(nil, raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return gateway.EncodeValue(val), nil
}

// SubagentListRow mirrors dsh SubagentCatalogEntry (subagent/
// subagent/src/control-types.ts:33-78). Activity must be one of
// 'running' | 'inactive' (NOT 'idle'); kind is 'child' | 'diagnostic'.
type SubagentListRow struct {
	Kind        string `json:"kind"`
	ID          string `json:"id"`
	Mode        string `json:"mode,omitempty"`
	Activity    string `json:"activity,omitempty"`
	HasChildren bool   `json:"hasChildren,omitempty"`
	Label       string `json:"label,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type SubagentListResult struct {
	Entries         []SubagentListRow `json:"entries"`
	ParentAvailable bool              `json:"parentAvailable"`
}

// TestSlashWireName_List — `subagents/list` (plural, slash-form) is
// the dsh canonical wire name. Regression for
// `go-harness-subagents-wire-name-2026-09`.
func TestSlashWireName_List(t *testing.T) {
	gw := newHarness(t)
	if _, ok := gw.LookupHandler("subagents/list"); !ok {
		t.Fatalf("subagents/list handler not registered (expected dsh canonical wire name)")
	}
	// Dot form is NOT canonical for subagents — the wire is plural
	// slash. We don't test dot-form here because the apiproxy
	// Register alias accepts both; this test pins the canonical name.
}

// TestList_NoSessionsStore_GracefulFailure — when no session store is
// mounted (boot-race), handleList returns a structured subagent-failed
// envelope rather than crashing. The dsh wire layer surfaces this
// without dropping the connection.
func TestList_NoSessionsStore_GracefulFailure(t *testing.T) {
	gw := newHarness(t)
	_, rpcErr := call(t, gw, "subagents/list", map[string]any{
		"parentSessionId": "sess-parent",
	})
	if rpcErr == nil {
		t.Fatalf("expected error when sessions store missing")
	}
	if rpcErr.Code != "gateway/internal" {
		t.Errorf("expected gateway/internal, got %q", rpcErr.Code)
	}
	// Details must carry parentSessionId (dsh expects it for retry hints).
	var details map[string]any
	_ = json.Unmarshal(rpcErr.Details, &details)
	if details["parentSessionId"] != "sess-parent" {
		t.Errorf("details.parentSessionId = %v, want sess-parent", details["parentSessionId"])
	}
}

// TestHistory_NoSessionsStore_GracefulFailure — same as list.
func TestHistory_NoSessionsStore_GracefulFailure(t *testing.T) {
	gw := newHarness(t)
	_, rpcErr := call(t, gw, "subagents/history", map[string]any{
		"parentSessionId": "sess-parent",
		"childSessionId":  "sess-child",
		"mode":            "one-shot",
	})
	if rpcErr == nil {
		t.Fatalf("expected error when sessions store missing")
	}
	if rpcErr.Code != "gateway/internal" {
		t.Errorf("expected gateway/internal, got %q", rpcErr.Code)
	}
}

// TestInterrupt_UnknownChild_NoOp — handleInterrupt does NOT call
// ListChildren first (unlike handleList / handleHistory); it directly
// hits the runtime's Interrupt authority check. With an unknown child
// the runtime returns nil (interrupt on absent target = no-op) and the
// handler returns {canceled: false, accepted: true} per dsh wire
// semantics. We just verify no panic + a value is returned.
func TestInterrupt_UnknownChild_NoOp(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "subagents/interruptByParent", map[string]any{
		"parentSessionId": "sess-parent",
		"childSessionId":  "sess-child",
		"mode":            "one-shot",
	})
	if rpcErr != nil {
		t.Fatalf("interrupt on unknown child: %+v", rpcErr)
	}
	if val == nil {
		t.Fatalf("handler returned nil value (expected {accepted: ...})")
	}
}

// TestInterruptWireName_NotInterrupt — the dsh canonical export is
// `interruptByParent`, not `interrupt`. The single-word form would
// silently fail because Register aliasing doesn't auto-derive it.
func TestInterruptWireName_NotInterrupt(t *testing.T) {
	gw := newHarness(t)
	if _, ok := gw.LookupHandler("subagents/interruptByParent"); !ok {
		t.Fatalf("subagents/interruptByParent not registered")
	}
	if _, ok := gw.LookupHandler("subagents/interrupt"); ok {
		t.Errorf("subagents/interrupt registered — dsh canonical is interruptByParent (regression!)")
	}
}

// TestPrompt_NotImplemented — go-harness has no live subagent
// provider mounted in this harness, so prompt returns a structured
// error (subagent-failed). Real prompt path requires a provider.
func TestPrompt_NotImplemented(t *testing.T) {
	gw := newHarness(t)
	_, rpcErr := call(t, gw, "subagents/prompt", map[string]any{
		"parentSessionId": "sess-parent",
		"childSessionId":  "sess-child",
		"mode":            "one-shot",
		"content":         []map[string]any{{"type": "text", "text": "hi"}},
		"clientTimeZone":  "UTC",
	})
	if rpcErr == nil {
		t.Fatalf("expected error from prompt")
	}
}

// use the package import to satisfy go vet's reference check.
var _ = subagentcontroller.ServiceName
