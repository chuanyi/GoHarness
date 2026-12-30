package llmcontroller_test

// llm.* + session.selectModel tests (Phase B.5 boundary-management
// regression suite).
//
// The LLM controller has more stub handlers than real ones (Phase 3 #6
// migration scope was "every handler now goes through RegisterTyped[T]"),
// so most of these tests assert the dsh wire shape of the stub return
// values:
//
//   - session.modelCatalog: must return the full dsh ModelCatalog wire
//     shape even when no LLM runtime is mounted — directory.ts reads
//     `.default`/`.routableProviders`/`.groups`/`.failures` and throws
//     TypeError on missing keys (regression for
//     go-harness-model-loading-2026-09-13).
//   - llm.models / llm.providers: return empty arrays when no runtime is
//     mounted (do not crash with nil).
//   - session.selectModel: real implementation writes the session's
//     default selection via session-controller (ref.Set).
//   - llm.discoverModels / llm.selectModel: explicit "not implemented"
//     envelopes (dsh graceful-degrade).

import (
	"encoding/json"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	llmcontroller "go-harness/host/typert/controllers/llm-controller"
	gateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
)

// newHarness builds a fresh cordis context with the llm-controller
// mounted. Returns the gateway so tests can drive handlers via
// LookupHandler.
func newHarness(t *testing.T) *gateway.Gateway {
	t.Helper()
	ctx := cordis.New()
	gw := gateway.NewForTest(ctx)
	if _, err := ctx.Provide("typertGateway", gw, nil); err != nil {
		t.Fatal(err)
	}
	// Provide an empty LLM runtime so the controller's `c.llmrt == nil`
	// path is exercised. Stub handlers in the controller return empty
	// arrays / graceful-degrade shapes when llmrt is nil — that's the
	// "no adapters registered yet" boot-race scenario.
	if _, err := ctx.Provide("llm", &llm.LlmRuntime{}, nil); err != nil {
		t.Fatal(err)
	}
	plugin, ok := loader.Resolve("llm-controller")
	if !ok {
		t.Fatal("llm-controller not registered")
	}
	if err := plugin.Apply(ctx, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	t.Cleanup(func() { _ = ctx.Dispose() })
	return gw
}

// call drives one unary llm.* / session.* RPC and returns the value or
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

// ModelCatalog mirrors the dsh ModelCatalog wire shape. Field names
// must stay in lock-step with `emptyModelCatalog` in plugin.go.
type ModelCatalog struct {
	Default           map[string]any `json:"default"`
	RoutableProviders []string       `json:"routableProviders"`
	Groups            []any          `json:"groups"`
	Failures          []any          `json:"failures"`
}

// TestSessionModelCatalog_NoRuntime — when no LLM runtime is mounted,
// the handler returns the dsh ModelCatalog graceful-degrade shape.
// directory.ts reads .default/.routableProviders/.groups/.failures —
// a missing key throws TypeError, pinning the UI at "正在加载模型…"
// (regression for `go-harness-model-loading-2026-09-13-session3`).
func TestSessionModelCatalog_NoRuntime(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "session.modelCatalog", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("session.modelCatalog: %+v", rpcErr)
	}
	var cat ModelCatalog
	if err := json.Unmarshal(val, &cat); err != nil {
		t.Fatalf("decode: %v body=%s", err, val)
	}
	if cat.Default == nil {
		t.Fatalf("default is nil — directory.ts would throw on default.provider")
	}
	if _, ok := cat.Default["provider"]; !ok {
		t.Fatalf("default.provider missing")
	}
	if _, ok := cat.Default["model"]; !ok {
		t.Fatalf("default.model missing")
	}
	if cat.RoutableProviders == nil {
		t.Fatalf("routableProviders is nil — should be []")
	}
	if cat.Groups == nil {
		t.Fatalf("groups is nil — should be []")
	}
	if cat.Failures == nil {
		t.Fatalf("failures is nil — should be []")
	}
}

// TestModels_NoRuntime_ReturnsEmptyArray — handler returns [] (not nil,
// not crash) when llmrt has no providers.
func TestModels_NoRuntime_ReturnsEmptyArray(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "llm.models", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("llm.models: %+v", rpcErr)
	}
	if len(val) == 0 || string(val) == "null" {
		t.Fatalf("llm.models returned null/empty (should be [])")
	}
}

// TestProviders_NoRuntime_ReturnsEmptyArray — handler returns []
// (matching llm.models).
func TestProviders_NoRuntime_ReturnsEmptyArray(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "llm.providers", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("llm.providers: %+v", rpcErr)
	}
	if len(val) == 0 || string(val) == "null" {
		t.Fatalf("llm.providers returned null/empty (should be [])")
	}
}

// TestListProviders_Alias — slash-form alias (llm/listProviders) returns
// the same shape as llm.providers.
func TestListProviders_Alias(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "llm/listProviders", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("llm/listProviders: %+v", rpcErr)
	}
	if len(val) == 0 || string(val) == "null" {
		t.Fatalf("llm/listProviders returned null/empty")
	}
}

// TestListConfigurableProviders_NoRuntime — returns [] when no providers
// are mounted (graceful-degrade for the settings page dropdown).
func TestListConfigurableProviders_NoRuntime(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "llm.listConfigurableProviders", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("llm.listConfigurableProviders: %+v", rpcErr)
	}
	if len(val) == 0 || string(val) == "null" {
		t.Fatalf("llm.listConfigurableProviders returned null/empty")
	}
}

// TestDiscoverModels_NotImplemented — handler returns the explicit
// not-implemented envelope (dsh graceful-degrade).
// llm.discoverModels without a registered discovery for the namespace is
// llm/model-discovery-rejected with the namespace in its details (dsh).
func TestDiscoverModels_RejectedWithoutDiscovery(t *testing.T) {
	gw := newHarness(t)
	_, rpcErr := call(t, gw, "llm.discoverModels", map[string]any{"settingsNs": "llm-nope", "baseURL": "http://127.0.0.1:1"})
	if rpcErr == nil || rpcErr.Code != "llm/model-discovery-rejected" {
		t.Fatalf("err = %+v, want llm/model-discovery-rejected", rpcErr)
	}
	var details map[string]any
	_ = json.Unmarshal(rpcErr.Details, &details)
	if details["settingsNs"] != "llm-nope" || details["baseURL"] != "http://127.0.0.1:1" {
		t.Fatalf("details = %v", details)
	}
}

// TestSelectModel_Stub — stub returns {selected: false}; dsh graceful
// path is a 200 + {selected: false} so the UI doesn't crash on the
// dsh shape.
func TestSelectModel_Stub(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "llm.selectModel", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("llm.selectModel: %+v", rpcErr)
	}
	var out struct {
		Selected bool `json:"selected"`
	}
	_ = json.Unmarshal(val, &out)
	if out.Selected {
		t.Errorf("selected = true, want false (stub)")
	}
}

// TestSessionModels_NoRuntime — session-scoped catalog falls back to
// the global catalog (both empty when no runtime mounted).
func TestSessionModels_NoRuntime(t *testing.T) {
	gw := newHarness(t)
	val, rpcErr := call(t, gw, "session.models", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("session.models: %+v", rpcErr)
	}
	if len(val) == 0 || string(val) == "null" {
		t.Fatalf("session.models returned null/empty")
	}
}

// TestSessionSelectModel_BadRequest — empty body should return
// bad-request (the handler validates SessionID).
func TestSessionSelectModel_BadRequest(t *testing.T) {
	gw := newHarness(t)
	_, rpcErr := call(t, gw, "session.selectModel", map[string]any{})
	if rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("expected bad-request, got %+v", rpcErr)
	}
}

// TestSlashAlias_DottedAndSlashBothResolve — confirms the slash-form
// aliases (llm/listModels, llm/listProviders, llm/selectModel,
// llm/discoverModels) all resolve through Register's dot/slash
// aliasing. Catches the regression where removing the alias loop
// would silently drop the slash-form calls that the dsh typert
// router emits.
func TestSlashAlias_DottedAndSlashBothResolve(t *testing.T) {
	gw := newHarness(t)
	cases := []struct{ dotted, slash string }{
		{"llm.models", "llm/listModels"},
		{"llm.providers", "llm/listProviders"},
		{"llm.discoverModels", "llm/discoverModels"},
		{"llm.selectModel", "llm/selectModel"},
	}
	for _, c := range cases {
		if _, ok := gw.LookupHandler(c.dotted); !ok {
			t.Errorf("dotted form %q not registered", c.dotted)
		}
		if _, ok := gw.LookupHandler(c.slash); !ok {
			t.Errorf("slash-form %q not registered (alias missing)", c.slash)
		}
	}
}

// use the package import to satisfy go vet's reference check (the
// controller's exported surface is consumed via loader.Resolve).
var _ = llmcontroller.ServiceName
