package subagentacp_test

import (
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/subagent"
	subagentacp "go-harness/core/subagent-acp"
)

// TestLoaderRegistered verifies init() registered the plugin under the
// expected key. The loader test here is local: it confirms the side effect
// of `func init() { loader.Register(Name, Plugin()) }` ran.
func TestLoaderRegistered(t *testing.T) {
	if _, ok := loader.Resolve(subagentacp.Name); !ok {
		t.Fatalf("loader entry %q not registered (init() side effect missing)", subagentacp.Name)
	}
}

// TestPluginAppliesAndRegisters verifies the plugin's Apply body runs
// against a fresh cordis context, registers an acpProvider under the
// configured providerName, and observes it via the runtime. P0 exit
// criterion: "empty provider registered successfully".
func TestPluginAppliesAndRegisters(t *testing.T) {
	ctx := cordis.New()
	// Provide the two services the plugin injects on.
	runtime := subagent.NewRuntime(ctx)
	if _, err := ctx.Provide("subagents", runtime, nil); err != nil {
		t.Fatalf("provide subagents: %v", err)
	}
	if _, err := ctx.Provide("subprocess", "stub-subprocess", nil); err != nil {
		t.Fatalf("provide subprocess: %v", err)
	}

	plugin, ok := loader.Resolve(subagentacp.Name)
	if !ok {
		t.Fatalf("plugin %q not registered", subagentacp.Name)
	}
	if err := plugin.Apply(ctx, map[string]any{
		"providerName":      "acp",
		"command":           "mock-acp-server",
		"permission":        "reject",
		"disposeEofGraceMs": 6000,
		"disposeGraceMs":    3000,
	}); err != nil {
		t.Fatalf("plugin.Apply: %v", err)
	}

	got, ok := runtime.GetProvider("acp")
	if !ok {
		t.Fatalf("provider %q not registered with subagents runtime", "acp")
	}
	if got.Name() != "acp" {
		t.Fatalf("provider name = %q, want acp", got.Name())
	}
	if got.InheritsParentContext() {
		t.Errorf("InheritsParentContext = true, want false (out-of-process)")
	}
	caps := got.Capabilities()
	if caps.OutputSchema || caps.DepthLimit || caps.ToolFilter || caps.Persona {
		t.Errorf("Capabilities = %+v, want all-false", caps)
	}
}

// TestApplyRejectsMissingCommand verifies Apply rejects a config without
// command (dsh parity: a missing command fails loud at load, not per start).
func TestApplyRejectsMissingCommand(t *testing.T) {
	ctx := cordis.New()
	runtime := subagent.NewRuntime(ctx)
	if _, err := ctx.Provide("subagents", runtime, nil); err != nil {
		t.Fatalf("provide subagents: %v", err)
	}
	if _, err := ctx.Provide("subprocess", "stub-subprocess", nil); err != nil {
		t.Fatalf("provide subprocess: %v", err)
	}
	plugin, ok := loader.Resolve(subagentacp.Name)
	if !ok {
		t.Fatalf("plugin %q not registered", subagentacp.Name)
	}
	if err := plugin.Apply(ctx, map[string]any{
		"providerName": "acp",
		"permission":   "reject",
	}); err == nil {
		t.Fatalf("Apply must reject config without command")
	}
}

// TestApplyRejectsBadPermission verifies the permission enum is enforced
// at load time.
func TestApplyRejectsBadPermission(t *testing.T) {
	ctx := cordis.New()
	runtime := subagent.NewRuntime(ctx)
	if _, err := ctx.Provide("subagents", runtime, nil); err != nil {
		t.Fatalf("provide subagents: %v", err)
	}
	if _, err := ctx.Provide("subprocess", "stub-subprocess", nil); err != nil {
		t.Fatalf("provide subprocess: %v", err)
	}
	plugin, ok := loader.Resolve(subagentacp.Name)
	if !ok {
		t.Fatalf("plugin %q not registered", subagentacp.Name)
	}
	if err := plugin.Apply(ctx, map[string]any{
		"providerName": "acp",
		"command":      "mock-acp-server",
		"permission":   "always",
	}); err == nil {
		t.Fatalf("Apply must reject unknown permission value")
	}
}
