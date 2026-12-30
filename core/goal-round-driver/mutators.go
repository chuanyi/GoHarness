package goalrounddriver

import (
	"fmt"

	"go-harness/core/goal"
	"go-harness/core/session"
)

// writePause appends a snapshot-bearing goal/change event that
// transitions the current goal to PhasePaused and disarms the
// runtime for the session. The driver calls this when it must drop
// its own round because a competing prompt arrived mid-flight or the
// pre-step fence rejected.
//
// The wire controller's Service does the same shape of work but
// lives in host/typert/controllers/; we duplicate the small piece
// here to keep core/goal-round-driver free of a controller dependency
// (core/ cannot import host/ — memory go-harness-frontend-cordis-arch).
func writePause(sess *session.Session, runtime *goal.Runtime, ref goal.GoalRef) error {
	prevState := foldCurrent(sess)
	if prevState.Current == nil {
		return fmt.Errorf("goal-round-driver: pause requires current goal")
	}
	prev := prevState.Current.Goal
	if prev.Ref.ID != ref.ID || prev.Ref.Revision != ref.Revision {
		return fmt.Errorf("goal-round-driver: stale ref %s/%d vs current %s/%d",
			ref.ID, ref.Revision, prev.Ref.ID, prev.Ref.Revision)
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpPause,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: ref.ID, Revision: ref.Revision + 1},
			Objective:     prev.Objective,
			Phase:         goal.GoalPhasePaused,
			MaxGoalRounds: prev.MaxGoalRounds,
		},
		RoundsStarted: prevState.Current.RoundsStarted,
		CreatedAt:     prevState.Current.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prevState, meta); err != nil {
		return err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	runtime.Set(sess.ID(), goal.ActivationDisarmed)
	return nil
}

// writeBlock appends a snapshot-bearing goal/change event that
// transitions the current goal to PhaseBlocked (with a stable code +
// human-readable message) and disarms the runtime. Called when
// roundsStarted has reached maxGoalRounds (round-limit) or when the
// pre-step fence rejects the round (prompt-rejected).
func writeBlock(sess *session.Session, runtime *goal.Runtime, ref goal.GoalRef, reason goal.GoalBlockReason) error {
	prevState := foldCurrent(sess)
	if prevState.Current == nil {
		return fmt.Errorf("goal-round-driver: block requires current goal")
	}
	prev := prevState.Current.Goal
	if prev.Ref.ID != ref.ID || prev.Ref.Revision != ref.Revision {
		return fmt.Errorf("goal-round-driver: stale ref %s/%d vs current %s/%d",
			ref.ID, ref.Revision, prev.Ref.ID, prev.Ref.Revision)
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpBlock,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: ref.ID, Revision: ref.Revision + 1},
			Objective:     prev.Objective,
			Phase:         goal.GoalPhaseBlocked,
			BlockedReason: &reason,
			MaxGoalRounds: prev.MaxGoalRounds,
		},
		RoundsStarted: prevState.Current.RoundsStarted,
		CreatedAt:     prevState.Current.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prevState, meta); err != nil {
		return err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	runtime.Set(sess.ID(), goal.ActivationDisarmed)
	return nil
}

// foldCurrent walks the session log and returns the projection cell.
// Used by write* helpers to read the pre-state before appending a
// new one. Same logic as the goal-controller Service's foldedState.
func foldCurrent(sess *session.Session) goal.GoalProjectionState {
	var state goal.GoalProjectionState
	for _, ev := range sess.Events() {
		state = goal.Apply(state, ev)
		if state.Failure != "" {
			return state
		}
	}
	return state
}
