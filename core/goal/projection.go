package goal

import (
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// ProjectionDefinition returns the `goal` fold unit (dsh
// GoalProjectionDefinition). Session-controller registers it during
// its `registerBuiltinProjections` step — keeping all client-visible
// units in one place avoids the projections-seed stripping earlier
// key values (see session-controller/projections.go header note).
//
// StateVersion=7 (dsh 6): bumped when user/message rounds started
// counting, so cached folds from before are rebuilt.
func ProjectionDefinition() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          ProjectionKey,
		StateVersion: 7,
		Init: func(_ session.Header) any {
			return GoalProjectionState{}
		},
		Apply: func(state any, ev session.Event) any {
			cur, _ := state.(GoalProjectionState)
			return Apply(cur, ev)
		},
		View: func(state any) any {
			cur, _ := state.(GoalProjectionState)
			if cur.Failure != "" {
				// Mirror dsh: the projection cell surfaces the first
				// replay failure verbatim. The browser's ui-goal
				// sees this and refuses to render stale state.
				return map[string]any{"failure": cur.Failure}
			}
			curp := cur.snapshot()
			if curp == nil {
				return nil
			}
			return *curp
		},
	}
}
