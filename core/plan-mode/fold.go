package planmode

import (
	"strings"

	"go-harness/core/session"
)

// Apply folds one session event into the projection state. Mirrors dsh
// planProjectionDefinition.apply (plan-mode/src/index.ts:136-155).
//
// State machine:
//
//	command/run (name=plan)            → set running {commandId, wanted}
//	                                       (args == undefined → state unchanged)
//	command/done (commandId == running) → wanted = success && wanted != active
//	plan/mode                          → active = event.active, wanted = nil
//	request/header                     → activeAtLastHeader = active
//
// All other events return state unchanged (reference equality drives
// the projection drive's skip-view-work gate).
func Apply(state PlanUnitState, ev session.Event) PlanUnitState {
	switch ev.Type {
	case "command/run":
		m, ok := ev.Data.(map[string]any)
		if !ok {
			return state
		}
		name, _ := m["name"].(string)
		if name != "plan" {
			return state
		}
		// dsh: if args === undefined, return state unchanged
		// (a /plan without args is a no-op fold).
		if _, hasArgs := m["args"]; !hasArgs {
			return state
		}
		args, _ := m["args"].(string)
		wanted := strings.TrimSpace(args) != "off"
		commandID, _ := m["commandId"].(string)
		state.Running = &PlanRunning{CommandID: commandID, Wanted: wanted}
		return state

	case "command/done":
		m, ok := ev.Data.(map[string]any)
		if !ok {
			return state
		}
		commandID, _ := m["commandId"].(string)
		if state.Running == nil || state.Running.CommandID != commandID {
			return state
		}
		kind, _ := m["kind"].(string)
		// dsh: success && wanted !== active → wanted; else null
		if kind == "success" && state.Running.Wanted != state.Active {
			w := state.Running.Wanted
			state.Wanted = &w
		} else {
			state.Wanted = nil
		}
		state.Running = nil
		return state

	case SessionEventType:
		m, ok := ev.Data.(map[string]any)
		if !ok {
			return state
		}
		// Active must be a boolean; reject anything else (mirror
		// dsh invariant.ts:20-26).
		active, ok := m["active"].(bool)
		if !ok {
			return state
		}
		state.Active = active
		state.Wanted = nil
		return state

	case "request/header":
		v := state.Active
		state.ActiveAtLastHeader = &v
		return state
	}
	return state
}

// View projects the unit's state to its client-visible wire payload
// (dsh planProjectionDefinition.wire.view).
func View(state PlanUnitState) PlanProjection {
	wanted := false
	hasWanted := false
	if state.Running != nil {
		wanted = state.Running.Wanted
		hasWanted = true
	} else if state.Wanted != nil {
		wanted = *state.Wanted
		hasWanted = true
	}
	pending := hasWanted && wanted != state.Active
	return PlanProjection{Active: state.Active, Pending: pending}
}
