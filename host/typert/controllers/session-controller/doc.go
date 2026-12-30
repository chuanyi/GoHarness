// Package sessioncontroller is the Go port of dsh
// @deepseek-ai/dsh-api-session-controller — the controller counterpart
// to the host-plane core/session and core/session-persistence services.
//
// Step 5 scope:
//
//   - relocate host/apiproxy/{sessions.go, session-resume.go,
//     session-title.go, session-export.go, projections.go (title/todos/
//     permissions subset), gateway_hub.go (serveSession* + serialize*) }
//     into this package.
//   - register endpoints (unary via typertgateway.Register, stream via
//     typertgateway.RegisterStream).
//   - install the web approval decider that bridges the approval.Service
//     gate to the legacy events.mux Hub (preserved for headless approval
//     path; Step 6 may move it to a generic broadcast channel).
//
// Step 5 leaves the original apiproxy code untouched. cordis.yml still
// points at apiproxy so the live serve mode is unaffected. Step 7 swaps
// cordis.yml to typert-gateway + this controller + the others.
package sessioncontroller

// ServiceName is the canonical cordis service name. Provided as
// "sessionController" so subagent-controller (Step 4+) can read derived
// state without depending on the gateway directly.
const ServiceName = "sessionController"

// Known knob event types whose broadcast also re-pushes the
// permissions projection (sandbox-mode / approval-policy / permission-
// preset changes affect which tools need approval).
//
// The set matches dsh sessionProjections' policy broadcast triggers:
// process one snapshot per knob event instead of every session/event.
var knobEventTypes = map[string]bool{
	"sandbox/mode":      true,
	"approval/policy":   true,
	"permission/preset": true,
}
