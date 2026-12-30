package goal

import (
	"encoding/json"
	"fmt"
	"time"

	"go-harness/core/session"
)

// validateSnapshotTransition enforces the durable phase state machine
// (dsh validateSnapshotTransition). The state machine admits:
//
//	active   <-> paused
//	active   -> blocked
//	active   -> complete
//	paused   -> active
//	blocked  -> active
//
// `edit` does not change phase. `create` establishes the initial
// active snapshot. `clear` is fold-handled separately (the meta
// shape is different and does not pass through this gate).
func validateSnapshotTransition(prev, next GoalPhase, op GoalOperation) error {
	// `prev == ""` is the "no current goal" sentinel (zero-value of
	// GoalProjectionState.Current == nil → prevPhase defaults to "").
	// It is only admissible for create; any other op with no prev is
	// the caller's bug (handled by applySnapshotChange's prev.Current
	// nil check).
	if op != GoalOpCreate && !prev.IsValid() {
		return NewGoalError(GoalErrInconsistent,
			fmt.Sprintf("invalid previous phase %q", string(prev)), nil)
	}
	if !next.IsValid() {
		return NewGoalError(GoalErrInvalidPhase,
			fmt.Sprintf("invalid next phase %q", string(next)), nil)
	}
	switch op {
	case GoalOpCreate:
		// create establishes the snapshot from nothing — the
		// "no prev" sentinel is the only acceptable prev. applySnapshotChange
		// also rejects create when a current snapshot exists.
		return nil
	case GoalOpEdit:
		// Edit keeps the phase; prev must equal next.
		if prev != next {
			return NewGoalError(GoalErrInvalidPhase,
				fmt.Sprintf("edit cannot change phase %q → %q", string(prev), string(next)), nil)
		}
		return nil
	case GoalOpPause:
		if prev != GoalPhaseActive || next != GoalPhasePaused {
			return NewGoalError(GoalErrInvalidPhase,
				fmt.Sprintf("pause requires active→paused, got %q→%q", string(prev), string(next)), nil)
		}
	case GoalOpResume:
		if (prev != GoalPhasePaused && prev != GoalPhaseBlocked) || next != GoalPhaseActive {
			return NewGoalError(GoalErrInvalidPhase,
				fmt.Sprintf("resume requires paused|blocked→active, got %q→%q", string(prev), string(next)), nil)
		}
	case GoalOpComplete:
		if prev != GoalPhaseActive || next != GoalPhaseComplete {
			return NewGoalError(GoalErrInvalidPhase,
				fmt.Sprintf("complete requires active→complete, got %q→%q", string(prev), string(next)), nil)
		}
	case GoalOpBlock:
		if prev != GoalPhaseActive || next != GoalPhaseBlocked {
			return NewGoalError(GoalErrInvalidPhase,
				fmt.Sprintf("block requires active→blocked, got %q→%q", string(prev), string(next)), nil)
		}
	default:
		return NewGoalError(GoalErrInconsistent,
			fmt.Sprintf("validateSnapshotTransition called with op=%q", string(op)), nil)
	}
	return nil
}

// ApplySnapshotChange folds one snapshot-bearing goal/change event into
// the projection state. Returns the updated state or an error if
// validation rejects the event. Exported so the wire controller can
// validate-then-append without re-implementing the strict fold.
func ApplySnapshotChange(prev GoalProjectionState, meta *SnapshotChangeMeta) (GoalProjectionState, error) {
	next := prev
	if next.Failure != "" {
		// Once the cell has reported a failure we stop folding — the
		// projection cell stays at its first failure verbatim (dsh
		// invariant).
		return prev, nil
	}
	if meta.Goal.Ref.ID == "" || meta.Goal.Ref.Revision <= 0 {
		return prev, NewGoalError(GoalErrInconsistent,
			"snapshot change carries empty id or non-positive revision", nil)
	}
	if meta.Goal.MaxGoalRounds <= 0 {
		return prev, NewGoalError(GoalErrRoundCapInvalid,
			fmt.Sprintf("maxGoalRounds=%d must be positive", meta.Goal.MaxGoalRounds), nil)
	}
	if meta.Goal.Objective == "" {
		return prev, NewGoalError(GoalErrEmptyObjective,
			"snapshot change carries empty objective", nil)
	}
	if meta.Goal.Phase == GoalPhaseBlocked && meta.Goal.BlockedReason == nil {
		return prev, NewGoalError(GoalErrInconsistent,
			"snapshot change with phase=blocked must carry blockedReason", nil)
	}
	if meta.Goal.Phase != GoalPhaseBlocked && meta.Goal.BlockedReason != nil {
		return prev, NewGoalError(GoalErrInconsistent,
			"snapshot change with phase!=blocked must not carry blockedReason", nil)
	}
	if meta.CreatedAt <= 0 || meta.UpdatedAt <= 0 {
		return prev, NewGoalError(GoalErrInconsistent,
			"snapshot change timestamps must be positive epoch millis", nil)
	}
	if meta.UpdatedAt < meta.CreatedAt {
		return prev, NewGoalError(GoalErrInconsistent,
			"snapshot change updatedAt precedes createdAt", nil)
	}

	prevPhase := GoalPhase("")
	var prevRef GoalRef
	var prevUpdatedAt int64
	if prev.Current != nil {
		prevPhase = prev.Current.Goal.Phase
		prevRef = prev.Current.Goal.Ref
		prevUpdatedAt = prev.Current.UpdatedAt
	}

	// seenGoalIds discipline: a non-clear mutation must reference the
	// current snapshot (id matches) OR establish a new id (no prev).
	switch meta.Operation {
	case GoalOpCreate:
		// A complete current goal is REPLACED on create (dsh parity:
		// packages/goal/goal/src/fold.ts:289-294 — `(state.goal !== undefined
		// && state.goal.phase !== 'complete')` is the only create blocker
		// besides a fresh-revision / phase=active / zero-rounds / unseen-id
		// shape check). The model-facing update_goal complete workflow
		// naturally drives goals into the complete phase, after which the
		// user-facing /goal command must be able to start a new objective
		// without forcing a /goal clear round-trip.
		if prev.Current != nil && prev.Current.Goal.Phase != GoalPhaseComplete {
			return prev, NewGoalError(GoalErrInconsistent,
				"create requires no current goal or a complete one to replace", nil)
		}
		if containsString(prev.SeenGoalIds, meta.Goal.Ref.ID) {
			return prev, NewGoalError(GoalErrIdReuse,
				fmt.Sprintf("create reuses seen id %q", string(meta.Goal.Ref.ID)), nil)
		}
	default:
		if prev.Current == nil {
			return prev, NewGoalError(GoalErrMissingGoal,
				fmt.Sprintf("%s requires an active goal", string(meta.Operation)), nil)
		}
		if prevRef.ID != meta.Goal.Ref.ID {
			return prev, NewGoalError(GoalErrInconsistent,
				fmt.Sprintf("%s carries id %q, current is %q",
					string(meta.Operation), string(meta.Goal.Ref.ID), string(prevRef.ID)), nil)
		}
		if meta.Goal.Ref.Revision != prevRef.Revision+1 {
			return prev, NewGoalError(GoalErrStaleRevision,
				fmt.Sprintf("%s revision=%d, want %d",
					string(meta.Operation), meta.Goal.Ref.Revision, prevRef.Revision+1), nil)
		}
		if meta.UpdatedAt < prevUpdatedAt {
			return prev, NewGoalError(GoalErrInconsistent,
				fmt.Sprintf("updatedAt=%d regressed from %d",
					meta.UpdatedAt, prevUpdatedAt), nil)
		}
	}

	if err := validateSnapshotTransition(prevPhase, meta.Goal.Phase, meta.Operation); err != nil {
		return prev, err
	}

	// Commit the new snapshot. seenGoalIds grows by exactly the new id
	// (no double-counting, no removal on clear — clear preserves the
	// id for replay uniqueness).
	next.Current = &GoalProjection{
		Goal:          meta.Goal,
		RoundsStarted: meta.RoundsStarted,
		CreatedAt:     meta.CreatedAt,
		UpdatedAt:     meta.UpdatedAt,
	}
	if !containsString(prev.SeenGoalIds, meta.Goal.Ref.ID) {
		next.SeenGoalIds = append(append([]GoalId(nil), prev.SeenGoalIds...), meta.Goal.Ref.ID)
	}
	return next, nil
}

// ApplyClearChange folds a clear goal/change event. The cleared
// snapshot ref is one past the current revision; seenGoalIds is
// preserved (id reuse remains forbidden even after clear). Exported.
func ApplyClearChange(prev GoalProjectionState, meta *ClearChangeMeta) (GoalProjectionState, error) {
	next := prev
	if next.Failure != "" {
		return prev, nil
	}
	if prev.Current == nil {
		return prev, NewGoalError(GoalErrMissingGoal,
			"clear requires an active goal", nil)
	}
	prevRef := prev.Current.Goal.Ref
	if meta.Cleared.ID != prevRef.ID {
		return prev, NewGoalError(GoalErrInconsistent,
			fmt.Sprintf("clear id=%q, current=%q",
				string(meta.Cleared.ID), string(prevRef.ID)), nil)
	}
	if meta.Cleared.Revision != prevRef.Revision+1 {
		return prev, NewGoalError(GoalErrStaleRevision,
			fmt.Sprintf("clear revision=%d, want %d",
				meta.Cleared.Revision, prevRef.Revision+1), nil)
	}
	if meta.ClearedAt < prev.Current.UpdatedAt {
		return prev, NewGoalError(GoalErrInconsistent,
			fmt.Sprintf("clearedAt=%d regressed from updatedAt=%d",
				meta.ClearedAt, prev.Current.UpdatedAt), nil)
	}
	next.Current = nil
	// seenGoalIds unchanged — id reuse remains forbidden.
	return next, nil
}

// containsString reports whether s contains target.
func containsString(s []GoalId, target GoalId) bool {
	for _, v := range s {
		if v == target {
			return true
		}
	}
	return false
}

// NowMillis returns the current epoch milliseconds. Injected by the
// wire controller (β-3) so tests can pin time.
var NowMillis = func() int64 { return time.Now().UnixMilli() }

// Apply folds one session event into the projection state. Snapshots
// every accepted mutation onto the cell's Current; clears tombstone
// out Current while preserving seenGoalIds. Unrelated events leave the
// state reference untouched (dsh fold — drive uses reference equality
// to skip view work).
func Apply(prev GoalProjectionState, ev session.Event) GoalProjectionState {
	if ev.Type == "user/message" {
		return applyRound(prev, ev.Data)
	}
	if ev.Type != SessionEventType {
		return prev
	}
	if prev.Failure != "" {
		return prev
	}
	// Sniff operation from the raw payload before we commit to the
	// typed shape — an inconsistent payload must not poison the cell
	// beyond recording the failure.
	raw, ok := ev.Data.(map[string]any)
	if !ok {
		return withFailure(prev, "goal/change event data must be a JSON object")
	}
	opRaw, _ := raw["operation"].(string)
	if opRaw == string(GoalOpClear) {
		meta, err := decodeClearChange(raw)
		if err != nil {
			return withFailure(prev, err.Error())
		}
		out, err := ApplyClearChange(prev, meta)
		if err != nil {
			return withFailure(prev, err.Error())
		}
		return out
	}
	meta, err := decodeSnapshotChange(raw)
	if err != nil {
		return withFailure(prev, err.Error())
	}
	out, err := ApplySnapshotChange(prev, meta)
	if err != nil {
		return withFailure(prev, err.Error())
	}
	return out
}

// applyRound counts an admitted goal round: the driver's round message
// (source metadata {goalId, revision, round}) landing in the log is what
// advances roundsStarted (dsh applyGoalEvent user/message branch). Without
// it the driver re-reserves round 1 forever and never reaches the cap.
// dsh fails the fold on an out-of-order round; the pre-step fence already
// drops stale reservations before they are logged, so a mismatch here is
// ignored rather than poisoning the cell.
func applyRound(prev GoalProjectionState, data any) GoalProjectionState {
	cur := prev.Current
	if prev.Failure != "" || cur == nil || cur.Goal.Phase != GoalPhaseActive {
		return prev
	}
	src, ok := roundSource(data)
	if !ok || src.GoalID != cur.Goal.Ref.ID || src.Revision != cur.Goal.Ref.Revision ||
		src.Round != cur.RoundsStarted+1 || src.Round > cur.Goal.MaxGoalRounds {
		return prev
	}
	next := *cur
	next.RoundsStarted = src.Round
	prev.Current = &next
	return prev
}

// roundSource reads the goal-round attribution of a user/message payload
// (an llm.Message live, a JSON map after a reload).
func roundSource(data any) (GoalMessageSource, bool) {
	m, ok := data.(map[string]any)
	if !ok {
		raw, err := json.Marshal(data)
		if err != nil || json.Unmarshal(raw, &m) != nil {
			return GoalMessageSource{}, false
		}
	}
	source, _ := m["source"].(map[string]any)
	meta, _ := source["metadata"].(map[string]any)
	id, _ := meta["goalId"].(string)
	if id == "" {
		return GoalMessageSource{}, false
	}
	num := func(v any) int {
		switch x := v.(type) {
		case int:
			return x
		case int64:
			return int(x)
		case float64:
			return int(x)
		case json.Number:
			n, _ := x.Int64()
			return int(n)
		}
		return 0
	}
	return GoalMessageSource{GoalID: GoalId(id), Revision: num(meta["revision"]), Round: num(meta["round"])}, true
}

// withFailure stamps the cell with its first replay failure.
func withFailure(prev GoalProjectionState, msg string) GoalProjectionState {
	if prev.Failure != "" {
		return prev
	}
	prev.Failure = msg
	return prev
}
