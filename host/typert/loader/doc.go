// Package typertloader walks the typertregistry snapshot plus the cordis
// loader entries to produce the catalog the browser needs:
//
//   - __DSH_BOOT__.entries  (host-side scan, served by frontend-static)
//   - plugin-inventory RPC  (live snapshot of mounted plugins)
//   - typed method list     (the dsh.api-remotes loader pre-walks)
//
// Aligns with dsh @deepseek-ai/dsh-typert-loader.
//
// P0-1 scope:
//   - Build the catalog from typertregistry.Snapshot() plus the cordis
//     loader.Entry list; expose the resulting Catalog as the
//     "typertCatalog" service so the gateway can serve it.
//
// Out of scope (P0-2+):
//   - codegen for typed Remote stubs (dsh typert-generator / tsdown-plugin).
//   - JSON Schema → zod-schema conversion for the browser.
package typertloader

import (
	typertregistry "go-harness/host/typert/registry"
)

// PluginView describes one mounted plugin for the catalog. Mirrors
// dsh DynamicCordisInventoryRow (subset).
type PluginView struct {
	PluginID         string        `json:"pluginId"`
	AgentID          string        `json:"agentId"` // "host" for static mounts
	Packages         []PackageView `json:"packages"`
	CurrentPackageID string        `json:"currentPackageId"`
	ActiveRun        RunView       `json:"activeRun"`
}

// PackageView describes one package within a plugin.
type PackageView struct {
	PackageID     string `json:"packageId"`
	Name          string `json:"name"`
	Purpose       string `json:"purpose"`
	HasHostHalf   bool   `json:"hasHostHalf"`
	HasClientHalf bool   `json:"hasClientHalf"`
}

// RunView describes the currently mounted run.
type RunView struct {
	PluginRunID string `json:"pluginRunId"`
	PackageID   string `json:"packageId"`
}

// MethodView describes one wire endpoint from the typertregistry snapshot.
type MethodView struct {
	Method     string `json:"method"`
	Namespace  string `json:"namespace"`
	Kind       string `json:"kind"` // "unary" | "stream"
	Privileged bool   `json:"privileged"`
	Summary    string `json:"summary,omitempty"`
}

// Catalog is the assembled view served to the browser.
type Catalog struct {
	Methods []MethodView `json:"methods"`
	Plugins []PluginView `json:"plugins"`
}

// Build assembles the catalog from the given registry snapshot and the
// plugin rows. P0-1 implementation: pass-through — later phases will
// cross-reference typertregistry entries to validate that every plugin
// that the browser sees has at least one Remote descriptor (or zero, if
// it is a host-only service like storage).
func Build(snapshot []*typertregistry.RemoteDescriptor, plugins []PluginView) Catalog {
	methods := make([]MethodView, 0, len(snapshot))
	for _, d := range snapshot {
		methods = append(methods, MethodView{
			Method:     d.Method,
			Namespace:  d.Namespace,
			Kind:       d.Kind.String(),
			Privileged: d.Privileged,
			Summary:    d.Summary,
		})
	}
	return Catalog{Methods: methods, Plugins: plugins}
}
