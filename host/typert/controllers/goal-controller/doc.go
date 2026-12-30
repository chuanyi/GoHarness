// Package goalcontroller wires the goals/* namespace onto the
// typertgateway. The goal service owns the durable goal/change event
// stream (Phase 3b-β); this controller exposes the user-facing
// mutations the browser calls to drive the GoalBar + /goal command.
//
// Aligns with dsh @deepseek-ai/dsh-api-goal-controller (the controller
// counterpart to the host-plane dsh-goal service).
//
// Methods (unary, goals.<x>):
//
//	goals.create
//	goals.edit
//	goals.pause
//	goals.resume
//	goals.complete
//	goals.clear
//
// The read side is intentionally absent — dsh design invariant:
// mutations only; the current goal value travels via the `goal`
// session projection cell (see session-controller/projections.go).
//
// State derivation lives in core/goal (domain + fold + projection); this
// controller validates the CAS ref, writes the goal/change event to the
// session log, and updates the process-local runtime activation.
//
// Inject: typertGateway, sessions, sessionProjection, goalRuntime.
package goalcontroller

// ServiceName is the canonical cordis service name.
const ServiceName = "goalController"
