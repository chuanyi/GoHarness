// Package workspacecontroller wires the workspace.* unary methods and the
// workspace/follow stream Remote onto the typertgateway.
//
// Aligns with dsh @deepseek-ai/dsh-api-workspace-controller.
//
// Methods (unary, workspace.<x>):
//
//	workspace.list
//	workspace.create
//	workspace.rename
//	workspace.delete
//	workspace.archive
//	workspace.insert
//	workspace.reorder
//
// Streams (workspace/<x> over /api/remote.mux):
//
//	workspace/follow — baseline (items + archivedSessionIds) +
//	  upsert/remove/order/archived increment frames from host hub.
//
// Persisted workspace registry lives in the storage "workspaces" domain
// (read on Apply, materialized at boot; lifecycle mutations write back).
//
// P0-1 scope:
//   - relocate host/apiproxy/workspaces.go (RPC methods) and
//     gateway_hub.go's serveWorkspaceFollow into this package.
//   - hold workspace records + state as the controller's own fields
//     (gateway no longer carries workspace state).
//
// Inject: typertGateway, typertRegistry, storage.
package workspacecontroller

// ServiceName is the canonical cordis service name.
const ServiceName = "workspaceController"

// WireStateKey is the storage domain key for the workspace registry.
const WireStateKey = "workspaces"
