// plugin-inventory: dsh @deepseek-ai/dsh-host-plugin-inventory.
//
// Step 6 scope: relocate host/apiproxy/dynamic-cordis.go (the
// dynamicCordisRunner.* RPC methods) into this controller.
package plugininventory

import (
	"encoding/json"

	"gocordis/cordis"
	"gocordis/loader"

	gateway "go-harness/host/typert/gateway"
)

// ServiceName is declared in doc.go.

// pluginManagerService is the service whose presence sets
// managementAvailable (plugin-manager-controller provides it).
const pluginManagerService = "pluginManager"

// Controller reads plugin-inventory state via gateway/cordis.
type Controller struct {
	ctx     *cordis.Context
	gateway *gateway.Gateway
	loader  *loader.Loader // pluginInventory.list 的 fiber 数据源
}

func init() { loader.Register("plugin-inventory", Plugin()) }

// Plugin wires the inventory controller.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "plugin-inventory",
		Inject: []string{"typertGateway", "pluginLoader"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return missingErr("typertGateway")
			}
			l, _ := cordis.GetAs[*loader.Loader](ctx, "pluginLoader")
			// pluginLoader 可选缺失：handler 在 loader 为 nil 时返回空 entries。
			c := &Controller{ctx: ctx, gateway: g, loader: l}
			c.registerMethods()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

// Typed request struct (gateway.RegisterTyped[T] consumer). All 5
// dynamicCordisRunner.* handlers ignore payload (no request fields), so a
// single empty struct serves them all. DecodeEnvelope tries
// {args:{request:{...}}} first, then top-level — both shapes satisfy the
// empty struct. pluginInventory/list takes no payload either.
type dynamicCordisRunnerReq struct{}

// The panel-lifecycle stubs declare dsh's parameter lists (contract parity);
// the values are accepted and unused.
type panelPluginReq struct {
	AgentID  string `json:"agentId"`
	PluginID string `json:"pluginId"`
}

type syncInspectManifestReq struct {
	Providers json.RawMessage `json:"providers"`
}

type resolveInspectQueryReq struct {
	AgentID    string          `json:"agentId"`
	RequestID  string          `json:"requestId"`
	Resolution json.RawMessage `json:"resolution"`
}

type pluginInventoryListReq struct{}

// registerMethods binds dynamicCordisRunner.* and pluginInventory/* RPC handlers.
// Phase 3 #3: all 5 dynamicCordisRunner handlers now go through
// gateway.RegisterTyped[T] with a shared empty req struct (no payload
// params). pluginInventory/list mirrors that convention.
func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[dynamicCordisRunnerReq](g, "dynamicCordisRunner/inventory", c.handleInventory)
	gateway.RegisterTyped[panelPluginReq](g, "dynamicCordisRunner/stopFromPanel", c.handleStopFromPanel)
	gateway.RegisterTyped[panelPluginReq](g, "dynamicCordisRunner/undefineFromPanel", c.handleUndefineFromPanel)
	gateway.RegisterTyped[syncInspectManifestReq](g, "dynamicCordisRunner/syncInspectManifest", c.handleSyncInspectManifest)
	gateway.RegisterTyped[resolveInspectQueryReq](g, "dynamicCordisRunner/resolveInspectQuery", c.handleResolveInspectQuery)
	gateway.RegisterTyped[pluginInventoryListReq](g, "pluginInventory/list", c.handleListInventory)
	c.registerRuntimeStubs()
}

// handleInventory returns one row per mounted plugin (dsh
// DynamicCordisInventoryRow subset).
func (c *Controller) handleInventory(_ *cordis.Context, _ dynamicCordisRunnerReq) (any, *gateway.RpcError) {
	entries, _ := cordis.GetAs[[]loader.Entry](c.ctx, "pluginCatalog")
	if entries == nil {
		return []any{}, nil
	}
	rows := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if e.ID == "" {
			continue
		}
		rows = append(rows, map[string]any{
			"pluginId": e.ID,
			"agentId":  "host",
			"packages": []map[string]any{{
				"packageId":     e.ID,
				"name":          e.Name,
				"purpose":       "static mount (cordis.yml / script plugin)",
				"hasHostHalf":   true,
				"hasClientHalf": false,
			}},
			"currentPackageId": e.ID,
			"activeRun": map[string]any{
				"pluginRunId": "run-" + e.ID,
				"packageId":   e.ID,
			},
		})
	}
	return rows, nil
}

// handleListInventory returns the dsh PluginInventorySnapshot shape
// ({entries:[{entryId, moduleName, enabled, fiberPhase}], agentPresets?:...})
// — the data source for the Settings → Plugins → 插件列表 tab in the
// dsh frontend (web-frontend/.../client/ui-settings-plugin-inventory).
//
// Groups (e.Group) and includes (e.Include != "") are skipped because they
// never carry a root fiber. agentPresets is omitted because the agent-preset
// roster is not mounted in this deployment; the dsh TS type marks it optional, so the
// UI still enters the ready state.
//
// Aligned with dsh host/plugin-inventory/src/index.ts:66-89 (`list()`).
func (c *Controller) handleListInventory(_ *cordis.Context, _ pluginInventoryListReq) (any, *gateway.RpcError) {
	if c.loader == nil {
		return c.withManagement(map[string]any{"entries": []map[string]any{}}), nil
	}
	rows := make([]map[string]any, 0, len(c.loader.Entries()))
	for _, e := range c.loader.Entries() {
		if e.ID == "" || e.Group || e.Include != "" {
			continue
		}
		rows = append(rows, map[string]any{
			"entryId":    e.ID,
			"moduleName": e.Name,
			"enabled":    !e.Disabled,
			"fiberPhase": fiberPhaseString(c.loader.Fiber(e.ID)),
		})
	}
	return c.withManagement(map[string]any{"entries": rows}), nil
}

// withManagement marks the snapshot managementAvailable while a
// pluginManager service is mounted (dsh plugin-inventory index.ts:98) — the
// plugin page renders its cards only then.
func (c *Controller) withManagement(snapshot map[string]any) map[string]any {
	if c.ctx != nil {
		if _, ok := c.ctx.Get(pluginManagerService); ok {
			snapshot["managementAvailable"] = true
		}
	}
	return snapshot
}

// fiberPhaseString projects a live Fiber (or nil) into the dsh
// PluginFiberPhase wire enum. Disposed maps to null per dsh convention
// (host/plugin-inventory/src/types.ts:7-13 + index.ts:36-43): disposed
// fibers are rendered as "未运行" (unobserved) in the UI.
//
// cordis.State.String() already returns the dsh-conformant lowercase
// strings ("pending"/"loading"/"active"/"failed"/"unloading"/"disposed"),
// so the only special case is Disposed → null.
func fiberPhaseString(f *cordis.Fiber) any {
	if f == nil {
		return nil
	}
	return fiberPhaseFromState(f.State())
}

// fiberPhaseFromState is the pure projection (cordis.State → dsh
// PluginFiberPhase wire value) extracted from fiberPhaseString so the
// state-mapping branch is unit-testable without mounting a real fiber.
func fiberPhaseFromState(s cordis.State) any {
	if s == cordis.Disposed {
		return nil
	}
	return s.String()
}

func (c *Controller) handleStopFromPanel(_ *cordis.Context, _ panelPluginReq) (any, *gateway.RpcError) {
	return map[string]any{
		"ok":      false,
		"reason":  "plugin-missing",
		"message": "stopping dynamic Cordis plugins from the panel is not implemented in this deployment",
	}, nil
}

func (c *Controller) handleUndefineFromPanel(_ *cordis.Context, _ panelPluginReq) (any, *gateway.RpcError) {
	return map[string]any{
		"ok":      false,
		"reason":  "plugin-missing",
		"message": "removing dynamic Cordis plugins from the panel is not implemented in this deployment",
	}, nil
}

func (c *Controller) handleSyncInspectManifest(_ *cordis.Context, _ syncInspectManifestReq) (any, *gateway.RpcError) {
	return nil, nil
}

func (c *Controller) handleResolveInspectQuery(_ *cordis.Context, _ resolveInspectQueryReq) (any, *gateway.RpcError) {
	return map[string]any{"accepted": false}, nil
}

func missingErr(name string) error {
	return &errMissing{name: name}
}

type errMissing struct{ name string }

func (e *errMissing) Error() string {
	return "plugin-inventory: required cordis service missing: " + e.name
}
