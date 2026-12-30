package agentloop

// turnBoundary projection (dsh packages/core/agent-loop/src/index.ts:42-94):
// host-side fold of turn/start + turn/end + step/start + step/end events
// from the session log. Consumers (plan-mode's hasOpenTurn probe, the
// browser's turn cursor, downstream statistics) read the cell through
// the standard projections.StateOf / projections.Snapshot path.
//
// The cell's `openTurnStartSeq` is non-null while a turn is open
// (between turn/start and turn/end). plan-mode uses it as the
// "is there an in-flight turn" gate — without this projection,
// hasOpenTurn always returns false and Set() always commits
// immediately instead of queueing for the next pre-step boundary
// (manifest §4 + memory go-harness-plan-chip-not-reproducible).

import (
	"encoding/json"

	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// TurnBoundaryProjectionKey is the canonical session-projection key
// (dsh turnBoundaryProjectionDefinition.key).
const TurnBoundaryProjectionKey = "turnBoundary"

// TurnBoundaryProjection is the host state for the turn boundary
// fold. Mirrors dsh packages/core/agent-loop/src/types/index.ts:7-23.
type TurnBoundaryProjection struct {
	// OpenTurnStartSeq is the seq of the turn/start event for the
	// currently-open turn; null between turns (and before the first
	// turn/start). Consumers should treat null as "no turn open".
	OpenTurnStartSeq *int64
	// LastStepStartSeq tracks the most recent step/start seq; used
	// by the browser turn cursor for rewind/replay boundaries.
	LastStepStartSeq *int64
	// LastStepBoundary captures the latest step event (start or end)
	// for the same rewind/replay support.
	LastStepBoundary *TurnBoundaryStep
	// LastTurn is the highest turn number observed; survives across
	// turn/end so a UI reload after a long run shows the current
	// turn count immediately.
	LastTurn int
}

// TurnBoundaryStep is the latest step/start or step/end marker.
type TurnBoundaryStep struct {
	Kind string // "start" or "end"
	Seq  int64
}

// turnBoundaryProjectionDef returns the fold unit registered by the
// session-controller on the projection registry (session-controller/
// projections.go:registerBuiltinProjections). StateVersion matches
// dsh (stateVersion: 2) — bump on serialized-state changes.
func turnBoundaryProjectionDef() sessionproj.ProjectionDefinition {
	return sessionproj.ProjectionDefinition{
		Key:          TurnBoundaryProjectionKey,
		StateVersion: 2,
		Init: func(_ session.Header) any {
			return TurnBoundaryProjection{}
		},
		Apply: func(state any, ev session.Event) any {
			cur, _ := state.(TurnBoundaryProjection)
			m, _ := ev.Data.(map[string]any)
			switch ev.Type {
			case "turn/start":
				openSeq := ev.Seq
				turnNum := 0
				if m != nil {
					// losslessjson round-trips numbers as
					// json.Number; the standard Go int cast
					// fails silently. Accept both shapes so
					// the fold stays correct regardless of
					// whether the producer used an int or
					// passed through the JSON path.
					if v, ok := m["turn"].(int); ok {
						turnNum = v
					} else if v, ok := m["turn"].(int64); ok {
						turnNum = int(v)
					} else if v, ok := m["turn"].(json.Number); ok {
						if n, err := v.Int64(); err == nil {
							turnNum = int(n)
						}
					} else if v, ok := m["turn"].(float64); ok {
						turnNum = int(v)
					}
				}
				cur.OpenTurnStartSeq = &openSeq
				cur.LastTurn = turnNum
			case "turn/end":
				cur.OpenTurnStartSeq = nil
			case "step/start":
				stepSeq := ev.Seq
				cur.LastStepStartSeq = &stepSeq
				cur.LastStepBoundary = &TurnBoundaryStep{Kind: "start", Seq: stepSeq}
			case "step/end":
				stepSeq := ev.Seq
				cur.LastStepBoundary = &TurnBoundaryStep{Kind: "end", Seq: stepSeq}
			default:
				return cur
			}
			return cur
		},
		View: func(state any) any {
			cur, _ := state.(TurnBoundaryProjection)
			openSeq := int64(-1)
			if cur.OpenTurnStartSeq != nil {
				openSeq = *cur.OpenTurnStartSeq
			}
			lastStepSeq := int64(-1)
			if cur.LastStepStartSeq != nil {
				lastStepSeq = *cur.LastStepStartSeq
			}
			var lastStep *map[string]any
			if cur.LastStepBoundary != nil {
				m := map[string]any{
					"kind": cur.LastStepBoundary.Kind,
					"seq":  cur.LastStepBoundary.Seq,
				}
				lastStep = &m
			}
			return map[string]any{
				"openTurnStartSeq": openSeq,
				"lastStepStartSeq": lastStepSeq,
				"lastStepBoundary": lastStep,
				"lastTurn":         cur.LastTurn,
			}
		},
	}
}

// TurnBoundaryProjectionDefinitionForTest exposes the projection
// definition for unit tests that build a minimal session-projection
// rig without going through the cordis loader.
func TurnBoundaryProjectionDefinitionForTest() sessionproj.ProjectionDefinition {
	return turnBoundaryProjectionDef()
}
