// Package subagentcontroller wires the subagent.* namespace onto the
// typertgateway. Subagents are process-wide singletons (dsh host plane);
// this controller exposes the methods that the browser calls to drive
// them.
//
// Aligns with dsh @deepseek-ai/dsh-api-subagent-controller (the controller
// counterpart to the host-plane dsh-subagent service).
//
// Methods (unary, subagent.<x>):
//
//	subagent.list
//	subagent.history
//	subagent.prompt
//	subagent.interrupt
//
// State derivation lives in core/subagent (descriptor v2 + continuable
// manager); this controller reads them and formats the wire response.
//
// P0-1 scope:
//   - relocate host/apiproxy/subagents.go into this package.
//
// Inject: typertGateway, typertRegistry, subagents, sessions,
//
//	sessionPersistence, agents.
package subagentcontroller

// ServiceName is the canonical cordis service name.
const ServiceName = "subagentController"
