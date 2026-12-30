// Package plugininventory serves two read surfaces over the typertgateway:
//
//  1. dynamicCordisRunner.* — backs the sidebar "Cordis Plugin" panel
//     (web-frontend/.../extensions/ui-cordis). inventory works; the
//     lifecycle methods (stopFromPanel / undefineFromPanel) degrade to
//     dsh's plugin-missing response shape because go-harness has no
//     mutable dynamic plugin registry in this build (porting
//     DynamicCordisRegistry is tracked as a future feature).
//
//  2. pluginInventory/list — backs the Settings → Plugins → 插件列表
//     tab (web-frontend/.../client/ui-settings-plugin-inventory).
//     Returns the dsh PluginInventorySnapshot shape. Data source is
//     the live gocordis loader (cmd/go-harness/main.go provides it as
//     the "pluginLoader" cordis service).
//
// Aligns with dsh @deepseek-ai/dsh-host-plugin-inventory and
// dsh @deepseek-ai/cordis-host-runner (lifecycle portion is stub-only).
//
// Methods (unary, dynamicCordisRunner.<x> and pluginInventory/<x>):
//
//	dynamicCordisRunner/inventory          — list mounted plugins.
//	dynamicCordisRunner/stopFromPanel      — stub: plugin-missing.
//	dynamicCordisRunner/undefineFromPanel  — stub: plugin-missing.
//	dynamicCordisRunner/syncInspectManifest — accept client manifest (no-op).
//	dynamicCordisRunner/resolveInspectQuery — host→client inspect (no-op).
//	dynamicCordisRunner/runHostHalf · getClientCode · resolveRequestRun ·
//	settleUserRun · reportRenderFailure · reportClientGuardFailure ·
//	invoke — run-surface stubs answering as dsh does for a plugin that does
//	not exist (runtime_stubs.go): go-harness cannot run TypeScript plugin
//	halves, so no dynamic definition ever exists.
//	pluginInventory/list                   — dsh PluginInventorySnapshot.
//
// Note: namespace is slash-delimited on the wire (dsh Remote descriptor
// pattern). The typertregistry.Register canonical form is slash here.
//
// Inject: typertGateway, pluginLoader.
package plugininventory

// ServiceName is the canonical cordis service name.
const ServiceName = "pluginInventory"
