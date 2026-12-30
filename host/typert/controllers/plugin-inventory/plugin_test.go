// Tests for the plugin-inventory controller. These pin the wire contract
// that the dsh frontend (Settings → Plugins → 插件列表 tab + sidebar Cordis
// Plugin panel) consumes:
//
//   - pluginInventory/list must return the dsh PluginInventorySnapshot
//     shape: {entries: [{entryId, moduleName, enabled, fiberPhase}], ...}.
//   - Groups / includes are filtered; disabled entries remain visible with
//     enabled=false (dsh convention).
//   - fiberPhase is the dsh PluginFiberPhase wire enum, with Disposed
//     mapped to null per dsh convention.
//   - dynamicCordisRunner.stopFromPanel / undefineFromPanel stay as
//     plugin-missing stubs (porting DynamicCordisRegistry is a separate
//     feature); the message copy is locked here so it does not regress
//     to the old "static plugin inventory" wording.
package plugininventory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	gateway "go-harness/host/typert/gateway"
)

// Register a no-op test fixture plugin so the loader's mount step finds a
// known name. Cannot use go-harness/boot here: its init() is reached
// through boot/register.go which already imports this package, forming a
// cycle ("imports go-harness/host/typert/controllers/plugin-inventory from
// register.go: import cycle not allowed in test").
func init() {
	loader.Register("plugin-inventory-test-fixture", &cordis.Plugin{
		Name: "plugin-inventory-test-fixture",
		Apply: func(_ *cordis.Context, _ any) error {
			return nil
		},
	})
}

func TestFiberPhaseString_NilFiberReturnsNil(t *testing.T) {
	if got := fiberPhaseString(nil); got != nil {
		t.Fatalf("expected nil for nil fiber, got %v", got)
	}
}

func TestFiberPhaseFromState_Mapping(t *testing.T) {
	cases := []struct {
		name string
		in   cordis.State
		want any
	}{
		{"pending", cordis.Pending, "pending"},
		{"loading", cordis.Loading, "loading"},
		{"active", cordis.Active, "active"},
		{"failed", cordis.Failed, "failed"},
		{"unloading", cordis.Unloading, "unloading"},
		// Disposed → null per dsh convention (UI renders "未运行").
		{"disposed-maps-to-null", cordis.Disposed, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fiberPhaseFromState(c.in); got != c.want {
				t.Errorf("fiberPhaseFromState(%d) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestHandleStopFromPanel_ReturnsPluginMissingStub(t *testing.T) {
	c := &Controller{}
	val, rpcErr := c.handleStopFromPanel(nil, panelPluginReq{})
	if rpcErr != nil {
		t.Fatalf("unexpected rpc error: %+v", rpcErr)
	}
	m, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T", val)
	}
	if m["ok"] != false {
		t.Errorf("expected ok=false, got %v", m["ok"])
	}
	if m["reason"] != "plugin-missing" {
		t.Errorf("expected reason=plugin-missing, got %v", m["reason"])
	}
	msg, _ := m["message"].(string)
	if !strings.Contains(msg, "not implemented in this deployment") {
		t.Errorf("expected message to mention 'not implemented in this deployment', got %q", msg)
	}
	// Guard against the old misleading copy coming back.
	if strings.Contains(msg, "static plugin inventory") {
		t.Errorf("message should no longer say 'static plugin inventory', got %q", msg)
	}
}

func TestHandleUndefineFromPanel_ReturnsPluginMissingStub(t *testing.T) {
	c := &Controller{}
	val, rpcErr := c.handleUndefineFromPanel(nil, panelPluginReq{})
	if rpcErr != nil {
		t.Fatalf("unexpected rpc error: %+v", rpcErr)
	}
	m, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T", val)
	}
	if m["ok"] != false || m["reason"] != "plugin-missing" {
		t.Errorf("expected ok=false reason=plugin-missing, got %+v", m)
	}
	msg, _ := m["message"].(string)
	if !strings.Contains(msg, "removing") {
		t.Errorf("expected message to mention 'removing', got %q", msg)
	}
	if strings.Contains(msg, "static plugin inventory") {
		t.Errorf("message should no longer say 'static plugin inventory', got %q", msg)
	}
}

func TestHandleListInventory_NilLoaderReturnsEmptyEntries(t *testing.T) {
	c := &Controller{loader: nil}
	val, rpcErr := c.handleListInventory(nil, pluginInventoryListReq{})
	if rpcErr != nil {
		t.Fatalf("unexpected rpc error: %+v", rpcErr)
	}
	m, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T", val)
	}
	entries, ok := m["entries"].([]map[string]any)
	if !ok {
		t.Fatalf("expected entries to be []map[string]any, got %T", m["entries"])
	}
	if len(entries) != 0 {
		t.Errorf("expected empty entries, got %d rows", len(entries))
	}
}

func TestHandleListInventory_EmptyLoaderReturnsEmptyEntries(t *testing.T) {
	ctx := cordis.New()
	l := loader.New(ctx)
	c := &Controller{ctx: ctx, gateway: gateway.New(nil, nil), loader: l}
	val, _ := c.handleListInventory(nil, pluginInventoryListReq{})
	m, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T", val)
	}
	entries, ok := m["entries"].([]map[string]any)
	if !ok {
		t.Fatalf("expected entries to be []map[string]any, got %T", m["entries"])
	}
	if len(entries) != 0 {
		t.Errorf("expected empty entries from fresh loader, got %d rows", len(entries))
	}
}

// inventoryFixtureYAML is a tiny cordis.yml with:
//   - one plain plugin (mounted via the test-fixture plugin registered
//     in this file's init())
//   - one group entry (no root fiber)
//   - one disabled entry (mounted but no fiber)
const inventoryFixtureYAML = `
- id: plain-1
  name: plugin-inventory-test-fixture
- id: group-1
  group: true
  entries:
    - id: nested-1
      name: plugin-inventory-test-fixture
- id: disabled-1
  name: plugin-inventory-test-fixture
  disabled: true
`

func writeInventoryFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "cordis.yml")
	if err := os.WriteFile(path, []byte(inventoryFixtureYAML), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func TestHandleListInventory_FiltersGroupsAndIncludesDisabled(t *testing.T) {
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.LoadFile(writeInventoryFixture(t)); err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	c := &Controller{ctx: ctx, gateway: gateway.New(nil, nil), loader: l}
	val, _ := c.handleListInventory(nil, pluginInventoryListReq{})
	m := val.(map[string]any)
	entries, ok := m["entries"].([]map[string]any)
	if !ok {
		t.Fatalf("expected entries to be []map[string]any, got %T", m["entries"])
	}

	// Expect two rows: plain-1 (enabled=true), disabled-1 (enabled=false).
	// group-1 is filtered (e.Group == true).
	byID := map[string]map[string]any{}
	for _, e := range entries {
		byID[e["entryId"].(string)] = e
	}
	if _, ok := byID["plain-1"]; !ok {
		t.Errorf("missing plain-1: %+v", entries)
	}
	if _, ok := byID["group-1"]; ok {
		t.Errorf("group-1 should be filtered: %+v", entries)
	}
	if d, ok := byID["disabled-1"]; !ok {
		t.Errorf("missing disabled-1: %+v", entries)
	} else if d["enabled"] != false {
		t.Errorf("disabled-1 should have enabled=false, got %v", d["enabled"])
	}
	if p, ok := byID["plain-1"]; ok {
		if p["moduleName"] != "plugin-inventory-test-fixture" {
			t.Errorf("plain-1 moduleName: want %q got %v", "plugin-inventory-test-fixture", p["moduleName"])
		}
		if p["enabled"] != true {
			t.Errorf("plain-1 should have enabled=true, got %v", p["enabled"])
		}
		// fiberPhase must be one of the dsh wire enum values OR nil
		// (cordis.Loading/Active are both valid for a freshly mounted plugin).
		switch p["fiberPhase"] {
		case "pending", "loading", "active", "failed", "unloading", nil:
		default:
			t.Errorf("plain-1 fiberPhase has unexpected value: %v", p["fiberPhase"])
		}
	}
}

func TestLoaderFiber_ReturnsFiber(t *testing.T) {
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.LoadFile(writeInventoryFixture(t)); err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	// plain-1: registered name → fiber is non-nil (could be Loading or Active
	// depending on Apply timing; just assert non-nil).
	if f := l.Fiber("plain-1"); f == nil {
		t.Errorf("Fiber(plain-1) expected non-nil, got nil")
	}
	// group-1: groups never produce a fiber (loader.go:422-425).
	if f := l.Fiber("group-1"); f != nil {
		t.Errorf("Fiber(group-1) expected nil, got %v", f)
	}
	// disabled-1: disabled entries are mounted but never get a fiber.
	if f := l.Fiber("disabled-1"); f != nil {
		t.Errorf("Fiber(disabled-1) expected nil, got %v", f)
	}
	// Unknown id → nil.
	if f := l.Fiber("nonexistent"); f != nil {
		t.Errorf("Fiber(nonexistent) expected nil, got %v", f)
	}
}

func TestHandleListInventory_ReturnedShapeMatchesDshSnapshot(t *testing.T) {
	// Lock the wire contract: every entry must have exactly the four dsh
	// fields (entryId/moduleName/enabled/fiberPhase). Adding a field here
	// would silently leak into the wire and break the dsh TypeScript
	// PluginInventoryEntry type, so require it explicitly.
	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.LoadFile(writeInventoryFixture(t)); err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	c := &Controller{ctx: ctx, gateway: gateway.New(nil, nil), loader: l}
	val, _ := c.handleListInventory(nil, pluginInventoryListReq{})
	m := val.(map[string]any)
	entries := m["entries"].([]map[string]any)
	if len(entries) == 0 {
		t.Fatalf("fixture should yield at least one entry, got 0")
	}
	wantKeys := []string{"entryId", "moduleName", "enabled", "fiberPhase"}
	for i, e := range entries {
		keys := map[string]bool{}
		for k := range e {
			keys[k] = true
		}
		if len(keys) != len(wantKeys) {
			t.Errorf("entry[%d] has %d keys, want %d: %+v", i, len(keys), len(wantKeys), e)
		}
		for _, k := range wantKeys {
			if !keys[k] {
				t.Errorf("entry[%d] missing required key %q: %+v", i, k, e)
			}
		}
	}
}

// managementAvailable mirrors dsh plugin-inventory: present exactly while a
// pluginManager service is mounted (the plugin page's card gate).
func TestHandleListInventory_ManagementAvailableFollowsPluginManager(t *testing.T) {
	ctx := cordis.New()
	c := &Controller{ctx: ctx, gateway: gateway.New(nil, nil), loader: loader.New(ctx)}
	val, _ := c.handleListInventory(nil, pluginInventoryListReq{})
	if _, ok := val.(map[string]any)["managementAvailable"]; ok {
		t.Fatalf("managementAvailable set without a pluginManager service: %v", val)
	}
	if _, err := ctx.Provide(pluginManagerService, struct{}{}, nil); err != nil {
		t.Fatalf("provide: %v", err)
	}
	val, _ = c.handleListInventory(nil, pluginInventoryListReq{})
	if got := val.(map[string]any)["managementAvailable"]; got != true {
		t.Fatalf("managementAvailable = %v, want true", got)
	}
}

// TestRunSurfaceStubs pins the seven dynamicCordisRunner run methods to
// dsh cordis-host-runner's answers for a plugin that does not exist.
func TestRunSurfaceStubs(t *testing.T) {
	c := &Controller{}
	missing := `no dynamic plugin "p1" in this process — it may have been removed or lost on DSH restart`
	if v, _ := c.handleRunHostHalf(nil, runHostHalfReq{PluginID: "p1"}); v.(map[string]any)["message"] != missing || v.(map[string]any)["ok"] != false {
		t.Fatalf("runHostHalf = %v", v)
	}
	if _, err := c.handleGetClientCode(nil, getClientCodeReq{PluginID: "p1"}); err == nil || err.Code != gateway.CodeInternal || err.Message != missing {
		t.Fatalf("getClientCode err = %v", err)
	}
	if v, _ := c.handleResolveRequestRun(nil, resolveRequestRunReq{}); v.(map[string]any)["accepted"] != false {
		t.Fatalf("resolveRequestRun = %v", v)
	}
	if v, _ := c.handleSettleUserRun(nil, settleUserRunReq{PluginID: "p1"}); v.(map[string]any)["reason"] != "plugin-missing" {
		t.Fatalf("settleUserRun = %v", v)
	}
	if v, err := c.handleRunFailureReport(nil, runFailureReportReq{}); v != nil || err != nil {
		t.Fatalf("report = %v %v", v, err)
	}
	if v, _ := c.handleInvoke(nil, invokeReq{PluginID: "p1"}); v.(map[string]any)["code"] != "plugin-not-running" ||
		v.(map[string]any)["message"] != `dynamic plugin "p1" is not running` {
		t.Fatalf("invoke = %v", v)
	}
}
