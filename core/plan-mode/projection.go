package planmode

import (
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// ProjectionDefinition returns the `plan` fold unit (dsh
// planProjectionDefinition). Session-controller registers it during
// its `registerBuiltinProjections` step — keeping all client-visible
// units in one place avoids the projections-seed stripping earlier
// key values (see session-controller/projections.go header note).
//
// StateVersion=3 matches dsh; bump on serialized-state changes.
func ProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          ProjectionKey,
		StateVersion: 3,
		Init: func(_ session.Header) any {
			return PlanUnitState{}
		},
		Apply: func(state any, ev session.Event) any {
			cur, _ := state.(PlanUnitState)
			return Apply(cur, ev)
		},
		View: func(state any) any {
			cur, _ := state.(PlanUnitState)
			return View(cur)
		},
	}
}
