package goalrounddriver

import (
	"reflect"

	"go-harness/core/goal"
	"go-harness/llm/llm"
)

// validReservation reports whether the live state still matches the
// queued reservation. It is the dsh validReservation gate, narrowed
// for Go:
//   - attempt is in PhaseClaimed (claimed, not yet admitted)
//   - attempt is not stale or canceled
//   - source/goal triple matches the reservation (id, revision, round)
//   - goal is current (latest projection cell matches id/revision)
//   - goal is active and armed
//   - round equals goal.roundsStarted+1 (no missed round)
//   - content matches the queued content bit-for-bit
//
// On any of these failing, the fence rejects the pre-step proposal
// and triggers redrive. The driver handles stale/missing goal by writing
// the corresponding goal/change event (block on prompt-rejected, pause
// on canceled race).
func validReservation(
	state *DriverState,
	currentGoal *goal.GoalView,
	content []llm.ContentBlock,
	source goal.GoalMessageSource,
) bool {
	if state == nil || state.Attempt == nil {
		return false
	}
	if state.Stopping {
		return false
	}
	if state.Attempt.Stale || state.Attempt.Cancelled { //nolint:misspell
		return false
	}
	if state.Attempt.Phase != PhaseClaimed {
		return false
	}
	// Reservation identity match.
	if state.Attempt.GoalID != source.GoalID ||
		state.Attempt.Revision != source.Revision ||
		state.Attempt.Round != source.Round {
		return false
	}
	// Content bit-for-bit match (dsh sameQueued uses isDeepStrictEqual).
	if !reflect.DeepEqual(state.Attempt.Content, content) {
		return false
	}
	// Live goal state.
	if currentGoal == nil {
		return false
	}
	if currentGoal.Snapshot.Ref.ID != source.GoalID ||
		currentGoal.Snapshot.Ref.Revision != source.Revision {
		return false
	}
	if currentGoal.Snapshot.Phase != goal.GoalPhaseActive {
		return false
	}
	if currentGoal.Activation != goal.ActivationArmed {
		return false
	}
	if source.Round != currentGoal.RoundsStarted+1 {
		return false
	}
	return true
}

// isGoalRoundSource reports whether a message source identifies one of
// the driver's synthetic continuation rounds (dsh isGoalRoundSource).
// round must be positive — the driver only ever queues positive-round
// sources; round=0 is reserved for unrelated user messages.
func isGoalRoundSource(source llm.Source) bool {
	meta, ok := source.Metadata["goalId"]
	if !ok {
		return false
	}
	_, hasRev := source.Metadata["revision"]
	_, hasRound := source.Metadata["round"]
	if !hasRev || !hasRound {
		return false
	}
	// goalId must be a non-empty string.
	if s, ok := meta.(string); !ok || s == "" {
		return false
	}
	return true
}

// extractGoalMessageSource reads the goal-round fields out of
// llm.Source.Metadata. Returns the source kind if it matches; otherwise
// zero value and false.
func extractGoalMessageSource(source llm.Source) (goal.GoalMessageSource, bool) {
	if !isGoalRoundSource(source) {
		return goal.GoalMessageSource{}, false
	}
	meta := source.Metadata
	id, _ := meta["goalId"].(string)
	rev, _ := toInt(meta["revision"])
	round, _ := toInt(meta["round"])
	return goal.GoalMessageSource{
		GoalID:   goal.GoalId(id),
		Revision: rev,
		Round:    round,
	}, true
}

// toInt reads any numeric shape the wire / in-memory layers can
// produce (int, float64, json.Number — not imported here, so accept
// float64 as the json layer's natural shape).
func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	}
	return 0, false
}

// agentGoalRoundMessage searches pre.Messages for one user message whose
// source identifies a goal-round. Returns the message + parsed source.
// Returns nil when no such message exists.
func agentGoalRoundMessage(messages []llm.Message) (*llm.Message, goal.GoalMessageSource, bool) {
	for i := range messages {
		m := &messages[i]
		if m.Role != llm.RoleUser {
			continue
		}
		if src, ok := extractGoalMessageSource(m.Source); ok {
			return m, src, true
		}
	}
	return nil, goal.GoalMessageSource{}, false
}

// registerFence installs the agent/pre-step waterfall listener. The
// listener inspects pre.Messages for a goal-round, validates the
// reservation via validReservation, and rejects the step on mismatch.
//
// onReject is invoked from inside the listener when the reservation
// fails — the caller is responsible for marking the attempt stale,
// restoring non-goal claimed messages, and triggering redrive.
//

// listenerErr is the test-stable sentinel returned from the fence on
// rejection. The runtime loop converts it to a GoalRefError-equivalent
// (dsh returns {kind:'reject'} via the PreStepDecision type).
type listenerErr struct{ msg string }

func (e *listenerErr) Error() string { return e.msg }
