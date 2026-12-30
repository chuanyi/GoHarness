// Package pluginmanagercontroller serves the Go-implementable subset of
// dsh @deepseek-ai/dsh-plugin-manager (0.1.7 `pluginManager` Remote) over
// go-harness's single static profile, cordis.yml (profile.go):
//
//   - listPlugins answers the loader's top-level entries (runtime state +
//     patch target); listBundles answers one read-only pseudo bundle
//     ("go-harness") whose rows are those entries, so the Web plugin page
//     shows their switches;
//   - setPluginEnabled rewrites the entry's `disabled:` line in cordis.yml
//     and answers restart-required (no HMR);
//   - bundles cannot be installed, removed, or switched (a Go host cannot
//     load npm/TypeScript bundles): registries answers pnpm's own registry
//     with no fallbacks, inspect refuses every spec (the install dialog
//     stops at "无法获取插件信息：<reason>"), and the remaining mutations
//     settle as a failed ChangeResult (`operation-error`) rather than an
//     RPC error.
//
// The plugin_manager tool (tools.go) exposes list_plugins / list_bundles /
// set_plugin behind danger-full-access or per-call approval.
package pluginmanagercontroller

import (
	"encoding/json"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	gateway "go-harness/host/typert/gateway"
)

// ServiceName is the service dsh plugin-inventory probes (ctx.get('pluginManager')).
const ServiceName = "pluginManager"

// unsupportedReason is shown under the install dialog's spec field.
const unsupportedReason = "go-harness 暂不支持安装插件"

func init() { loader.Register("plugin-manager-controller", Plugin()) }

// Controller serves the `pluginManager` and `pluginRegistryProbe` namespaces.
type Controller struct {
	prof *profile
}

// Plugin registers the endpoints and provides the pluginManager service.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "plugin-manager-controller",
		Inject: []string{"typertGateway"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return fmt.Errorf("plugin-manager-controller: typertGateway service not available")
			}
			c := &Controller{prof: newProfile(ctx)}
			c.register(g)
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

type emptyReq struct{}

// Request structs declare the full dsh parameter lists so the contract
// matches; the options are accepted and unused.

type inspectReq struct {
	Spec    string          `json:"spec"`
	Options json.RawMessage `json:"options"`
}

type pluginToggleReq struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

type bundleToggleReq struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

type installReq struct {
	Spec    string          `json:"spec"`
	Options json.RawMessage `json:"options"`
}

type removeReq struct {
	Name string `json:"name"`
}

type requestIDReq struct {
	RequestID string `json:"requestId"`
}

type exemptionReq struct {
	PackageVersion string `json:"packageVersion"`
	RuntimeVersion string `json:"runtimeVersion"`
	Enabled        bool   `json:"enabled"`
	AcceptRisk     bool   `json:"acceptRisk"`
}

func (c *Controller) register(g *gateway.Gateway) {
	gateway.RegisterTyped[emptyReq](g, "pluginManager/listBundles", c.handleListBundles)
	gateway.RegisterTyped[emptyReq](g, "pluginManager/listPlugins", c.handleListPlugins)
	gateway.RegisterTyped[emptyReq](g, "pluginManager/listVersionExemptions", c.handleListVersionExemptions)
	gateway.RegisterTyped[emptyReq](g, "pluginManager/registries", c.handleRegistries)
	gateway.RegisterTyped[inspectReq](g, "pluginManager/inspect", c.handleInspect)
	gateway.RegisterTyped[pluginToggleReq](g, "pluginManager/setPluginEnabled", c.handleSetPluginEnabled)
	gateway.RegisterTyped[bundleToggleReq](g, "pluginManager/setBundleEnabled", c.handleSetBundleEnabled)
	gateway.RegisterTyped[installReq](g, "pluginManager/installBundle", c.handleInstallBundle)
	gateway.RegisterTyped[removeReq](g, "pluginManager/removeBundle", c.handleRemoveBundle)
	gateway.RegisterTyped[requestIDReq](g, "pluginManager/waitForInstall", c.handleWaitForInstall)
	gateway.RegisterTyped[requestIDReq](g, "pluginManager/cancelInstall", c.handleCancelInstall)
	gateway.RegisterTyped[exemptionReq](g, "pluginManager/setVersionExemption", c.handleSetVersionExemption)
	gateway.RegisterTyped[emptyReq](g, "pluginRegistryProbe/fastest", c.handleFastest)
}

// handleListBundles answers the profile pseudo bundle (dsh BundleInfo[]).
func (c *Controller) handleListBundles(_ *cordis.Context, _ emptyReq) (any, *gateway.RpcError) {
	return c.prof.listBundles(), nil
}

// handleListPlugins answers the profile's plugin entries (dsh PluginInfo[]).
func (c *Controller) handleListPlugins(_ *cordis.Context, _ emptyReq) (any, *gateway.RpcError) {
	return c.prof.listPlugins(), nil
}

func (c *Controller) handleListVersionExemptions(_ *cordis.Context, _ emptyReq) (any, *gateway.RpcError) {
	return map[string]any{"exemptions": map[string]any{}, "warnings": []any{}}, nil
}

// handleRegistries answers dsh PluginRegistries: pnpm's own registry (null),
// no fallbacks, unresolved.
func (c *Controller) handleRegistries(_ *cordis.Context, _ emptyReq) (any, *gateway.RpcError) {
	return map[string]any{"registry": nil, "fallbackRegistries": []any{}, "resolved": nil}, nil
}

// handleInspect refuses every spec (dsh PluginSpecInspection, status refused).
func (c *Controller) handleInspect(_ *cordis.Context, _ inspectReq) (any, *gateway.RpcError) {
	return map[string]any{"status": "refused", "problem": "unknown", "reason": unsupportedReason}, nil
}

func (c *Controller) handleSetPluginEnabled(_ *cordis.Context, req pluginToggleReq) (any, *gateway.RpcError) {
	return c.prof.setPluginEnabled(req.ID, req.Enabled), nil
}

func (c *Controller) handleSetBundleEnabled(_ *cordis.Context, req bundleToggleReq) (any, *gateway.RpcError) {
	return failedChange("enable", req.Name), nil
}

func (c *Controller) handleInstallBundle(_ *cordis.Context, req installReq) (any, *gateway.RpcError) {
	return failedChange("install", req.Spec), nil
}

func (c *Controller) handleRemoveBundle(_ *cordis.Context, req removeReq) (any, *gateway.RpcError) {
	return failedChange("remove", req.Name), nil
}

func (c *Controller) handleSetVersionExemption(_ *cordis.Context, req exemptionReq) (any, *gateway.RpcError) {
	return failedChange("install", req.PackageVersion), nil
}

// handleWaitForInstall: no installation ever starts (dsh answers null for an
// unknown request id).
func (c *Controller) handleWaitForInstall(_ *cordis.Context, _ requestIDReq) (any, *gateway.RpcError) {
	return nil, nil
}

// handleCancelInstall: nothing runs (dsh PluginInstallCancellation).
func (c *Controller) handleCancelInstall(_ *cordis.Context, _ requestIDReq) (any, *gateway.RpcError) {
	return map[string]any{"status": "not-running"}, nil
}

// handleFastest: no mirror is probed (dsh string | null).
func (c *Controller) handleFastest(_ *cordis.Context, _ emptyReq) (any, *gateway.RpcError) {
	return nil, nil
}

// failedChange is the dsh ChangeResult for a refused operation.
func failedChange(stage, target string) map[string]any {
	return map[string]any{
		"changed":     false,
		"application": "failed",
		"stage":       stage,
		"target":      target,
		"error":       map[string]any{"code": "operation-error", "diagnostic": unsupportedReason},
	}
}
