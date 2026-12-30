// Package settingscontroller wires the settings.* namespace onto the
// typertgateway. All methods delegate to the core/settings service.
//
// Aligns with dsh @deepseek-ai/dsh-api-settings-controller.
//
// Methods (unary, settings.<x>):
//
//	settings.describe          — exposed namespaces + revision.
//	settings.list              — list values in a namespace.
//	settings.get               — read one namespace.
//	settings.update            — replace whole document (privileged).
//	settings.mutate            — patch one namespace (privileged).
//	settings.exposedNamespaces — read the wire whitelist.
//
// Wire-level error mapping (dsh closed union):
//
//	missing service           → code "gateway/internal" (dsh settingsAbsent)
//	namespace not exposed     → code "settings-not-exposed"
//	revision conflict          → code "settings-conflict"
//	seam rejection             → code "settings/rejected"
//
// P0-1 scope:
//   - relocate host/apiproxy/settings.go into this package.
//
// Inject: typertGateway, typertRegistry, settings.
package settingscontroller

// ServiceName is the canonical cordis service name.
const ServiceName = "settingsController"
