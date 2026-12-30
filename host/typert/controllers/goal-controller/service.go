package goalcontroller

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
)

// Service owns the goal mutation logic (dsh GoalService core; the wire
// controller in plugin.go is a thin adapter). All methods take a live
// Agent (not just a session id) so the controller can verify the live
// identity (dsh exact-live-agent identity assertion) and so activation
// updates are scoped to the same agent subtree.
type Service struct {
	ctx      *cordis.Context
	sessions *session.Store
	runtime  *goal.Runtime
}

// NewService builds the service from its cordis dependencies.
func NewService(
	ctx *cordis.Context,
	sessions *session.Store,
	_ *sessionproj.SessionProjectionRegistry, // reserved for future drives; not used by Service today
	runtime *goal.Runtime,
) *Service {
	return &Service{
		ctx:      ctx,
		sessions: sessions,
		runtime:  runtime,
	}
}

// Create establishes a new goal and arms the runtime for the session
// (dsh goals.create → arm). The caller may omit maxGoalRounds; the
// service resolves it from goal.DefaultMaxGoalRounds.
//
// A complete current goal is REPLACED (dsh parity:
// packages/goal/goal/src/index.ts:307 — `current.phase !== 'complete'`).
// This avoids the user-facing "I have to /goal clear first just to start
// over" dance that the model-facing `update_goal complete` workflow
// naturally produces: after the model completes a goal the projection
// cell still holds a complete snapshot, and the next /goal must mint a
// fresh ID/revision 1 without forcing the user through a manual clear.
func (s *Service) Create(a agent.Agent, req goal.CreateGoalRequest) (goal.GoalRef, error) {
	if req.Objective == "" {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrEmptyObjective,
			"create requires a non-empty objective", nil)
	}
	if req.MaxGoalRounds == 0 {
		req.MaxGoalRounds = goal.DefaultMaxGoalRounds
	} else if req.MaxGoalRounds < 0 {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrRoundCapInvalid,
			fmt.Sprintf("maxGoalRounds=%d must be positive", req.MaxGoalRounds), nil)
	}
	prev := s.readCurrent(a.Session())
	if prev != nil && prev.Goal.Phase != goal.GoalPhaseComplete {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrInconsistent,
			fmt.Sprintf("create requires no current goal or a complete one to replace (current phase=%s)",
				string(prev.Goal.Phase)), nil)
	}
	now := goal.NowMillis()
	id := newGoalID()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpCreate,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: goal.GoalId(id), Revision: 1},
			Objective:     req.Objective,
			Phase:         goal.GoalPhaseActive,
			MaxGoalRounds: req.MaxGoalRounds,
		},
		RoundsStarted: 0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(goal.GoalProjectionState{}, meta); err != nil {
		return goal.GoalRef{}, err
	}
	a.Session().Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	s.runtime.Set(a.Session().ID(), goal.ActivationArmed)
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: a.Session().ID(),
		Operation: meta.Operation,
		Ref:       meta.Goal.Ref,
		Goal: &goal.GoalView{
			Snapshot:      meta.Goal,
			RoundsStarted: meta.RoundsStarted,
			CreatedAt:     meta.CreatedAt,
			UpdatedAt:     meta.UpdatedAt,
			Activation:    goal.ActivationArmed,
		},
	})
	return meta.Goal.Ref, nil
}

// Edit replaces objective and/or maxGoalRounds on the current goal
// without changing phase. CAS checks the caller-supplied ref.
func (s *Service) Edit(a agent.Agent, ref goal.GoalRef, req goal.EditGoalRequest) (goal.GoalRef, error) {
	if !req.HasAny() {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrEditEmpty,
			"edit requires at least one of objective or maxGoalRounds", nil)
	}
	if req.MaxGoalRounds != nil && *req.MaxGoalRounds <= 0 {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrRoundCapInvalid,
			fmt.Sprintf("maxGoalRounds=%d must be positive", *req.MaxGoalRounds), nil)
	}
	prev := s.readCurrent(a.Session())
	if prev == nil {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrMissingGoal,
			"edit requires an active goal", nil)
	}
	if prev.Goal.Ref.ID != ref.ID || prev.Goal.Ref.Revision != ref.Revision {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrStaleRevision,
			fmt.Sprintf("expected ref %s/%d, current %s/%d",
				ref.ID, ref.Revision, prev.Goal.Ref.ID, prev.Goal.Ref.Revision), nil)
	}
	prevState := s.foldedState(a.Session())
	newObjective := prev.Goal.Objective
	if req.Objective != nil {
		newObjective = *req.Objective
	}
	newMax := prev.Goal.MaxGoalRounds
	if req.MaxGoalRounds != nil {
		newMax = *req.MaxGoalRounds
	}
	if newObjective == "" {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrEmptyObjective,
			"edit cannot leave objective empty", nil)
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpEdit,
		Goal: goal.GoalSnapshot{
			Ref: goal.GoalRef{
				ID:       prev.Goal.Ref.ID,
				Revision: prev.Goal.Ref.Revision + 1,
			},
			Objective:     newObjective,
			Phase:         prev.Goal.Phase,
			BlockedReason: prev.Goal.BlockedReason,
			MaxGoalRounds: newMax,
		},
		RoundsStarted: prev.RoundsStarted,
		CreatedAt:     prev.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prevState, meta); err != nil {
		return goal.GoalRef{}, err
	}
	a.Session().Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	// Edit keeps the activation state — armed stays armed, disarmed stays
	// disarmed (dsh edit is silent on activation).
	act := goal.ActivationDisarmed
	if s.runtime != nil {
		act = s.runtime.Get(a.Session().ID()).Activation
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: a.Session().ID(),
		Operation: meta.Operation,
		Ref:       meta.Goal.Ref,
		Goal: &goal.GoalView{
			Snapshot:      meta.Goal,
			RoundsStarted: meta.RoundsStarted,
			CreatedAt:     meta.CreatedAt,
			UpdatedAt:     meta.UpdatedAt,
			Activation:    act,
		},
	})
	return meta.Goal.Ref, nil
}

// Pause transitions active → paused and disarms the runtime.
func (s *Service) Pause(a agent.Agent, ref goal.GoalRef) (goal.GoalRef, error) {
	return s.transition(a, ref, goal.GoalOpPause, goal.GoalPhasePaused, false)
}

// Resume transitions paused|blocked → active and arms the runtime.
func (s *Service) Resume(a agent.Agent, ref goal.GoalRef) (goal.GoalRef, error) {
	return s.transition(a, ref, goal.GoalOpResume, goal.GoalPhaseActive, true)
}

// Complete transitions active → complete and disarms the runtime.
func (s *Service) Complete(a agent.Agent, ref goal.GoalRef) (goal.GoalRef, error) {
	return s.transition(a, ref, goal.GoalOpComplete, goal.GoalPhaseComplete, false)
}

// Clear tombstones the current goal and disarms the runtime (dsh
// goals.clear). The cleared ref revision is one past the current.
func (s *Service) Clear(a agent.Agent, ref goal.GoalRef) (goal.GoalRef, error) {
	prev := s.readCurrent(a.Session())
	if prev == nil {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrMissingGoal,
			"clear requires an active goal", nil)
	}
	if prev.Goal.Ref.ID != ref.ID || prev.Goal.Ref.Revision != ref.Revision {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrStaleRevision,
			fmt.Sprintf("expected ref %s/%d, current %s/%d",
				ref.ID, ref.Revision, prev.Goal.Ref.ID, prev.Goal.Ref.Revision), nil)
	}
	now := goal.NowMillis()
	meta := &goal.ClearChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpClear,
		Cleared: goal.GoalRef{
			ID:       prev.Goal.Ref.ID,
			Revision: prev.Goal.Ref.Revision + 1,
		},
		ClearedAt: now,
	}
	if _, err := goal.ApplyClearChange(s.foldedState(a.Session()), meta); err != nil {
		return goal.GoalRef{}, err
	}
	a.Session().Append(goal.SessionEventType, goal.EncodeClearChange(meta))
	s.runtime.Set(a.Session().ID(), goal.ActivationDisarmed)
	// Clear is a tombstone — Goal is nil (driver sees view==nil and
	// returns from drive()).
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: a.Session().ID(),
		Operation: meta.Operation,
		Ref:       meta.Cleared,
		Goal:      nil,
	})
	return meta.Cleared, nil
}

// transition handles the three ops that change phase (pause/resume/
// complete). arm is true for resume (driver allowed to continue),
// false for pause/complete (driver must stop).
func (s *Service) transition(a agent.Agent, ref goal.GoalRef, op goal.GoalOperation, next goal.GoalPhase, arm bool) (goal.GoalRef, error) {
	prev := s.readCurrent(a.Session())
	if prev == nil {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrMissingGoal,
			fmt.Sprintf("%s requires an active goal", string(op)), nil)
	}
	if prev.Goal.Ref.ID != ref.ID || prev.Goal.Ref.Revision != ref.Revision {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrStaleRevision,
			fmt.Sprintf("expected ref %s/%d, current %s/%d",
				ref.ID, ref.Revision, prev.Goal.Ref.ID, prev.Goal.Ref.Revision), nil)
	}
	// Round-budget gate on resume: a goal whose roundsStarted has
	// caught up to its maxGoalRounds cap stays blocked (dsh round-limit
	// guard). The driver normally auto-blocks before reaching this gate;
	// this is the user-facing fence.
	if op == goal.GoalOpResume && prev.RoundsStarted >= prev.Goal.MaxGoalRounds {
		return goal.GoalRef{}, goal.NewGoalError(goal.GoalErrRoundExhausted,
			fmt.Sprintf("roundsStarted=%d reached maxGoalRounds=%d",
				prev.RoundsStarted, prev.Goal.MaxGoalRounds), nil)
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: op,
		Goal: goal.GoalSnapshot{
			Ref: goal.GoalRef{
				ID:       prev.Goal.Ref.ID,
				Revision: prev.Goal.Ref.Revision + 1,
			},
			Objective:     prev.Goal.Objective,
			Phase:         next,
			MaxGoalRounds: prev.Goal.MaxGoalRounds,
		},
		RoundsStarted: prev.RoundsStarted,
		CreatedAt:     prev.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(s.foldedState(a.Session()), meta); err != nil {
		return goal.GoalRef{}, err
	}
	a.Session().Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	var act goal.GoalActivation
	if arm {
		act = goal.ActivationArmed
	} else {
		act = goal.ActivationDisarmed
	}
	if s.runtime != nil {
		s.runtime.Set(a.Session().ID(), act)
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: a.Session().ID(),
		Operation: meta.Operation,
		Ref:       meta.Goal.Ref,
		Goal: &goal.GoalView{
			Snapshot:      meta.Goal,
			RoundsStarted: meta.RoundsStarted,
			CreatedAt:     meta.CreatedAt,
			UpdatedAt:     meta.UpdatedAt,
			Activation:    act,
		},
	})
	return meta.Goal.Ref, nil
}

// Get returns the agent's current goal as a view with its process-local
// activation (dsh goals.get), or nil when no goal is current.
func (s *Service) Get(a agent.Agent) *goal.GoalView {
	cur := s.readCurrent(a.Session())
	if cur == nil {
		return nil
	}
	act := goal.ActivationDisarmed
	if s.runtime != nil {
		act = s.runtime.Get(a.Session().ID()).Activation
	}
	return &goal.GoalView{
		Snapshot:      cur.Goal,
		RoundsStarted: cur.RoundsStarted,
		CreatedAt:     cur.CreatedAt,
		UpdatedAt:     cur.UpdatedAt,
		Activation:    act,
	}
}

// readCurrent folds the session log and returns the current goal
// projection (or nil when no goal is current). folding directly avoids
// the projection-drive lag: the registry's cell may not yet reflect
// the most recent append when the wire controller reads it back.
func (s *Service) readCurrent(sess *session.Session) *goal.GoalProjection {
	return s.foldedState(sess).Current
}

// foldedState walks the session log and folds every goal/change event
// to recover the durable internal state. Used by Edit/transition to
// validate against the strict fold before appending (CAS + phase +
// timestamp monotonicity).
func (s *Service) foldedState(sess *session.Session) goal.GoalProjectionState {
	var state goal.GoalProjectionState
	for _, ev := range sess.Events() {
		state = goal.Apply(state, ev)
		if state.Failure != "" {
			return state
		}
	}
	return state
}

// newGoalID returns a fresh "g_<16hex>" id. crypto/rand bytes get
// hex-encoded; collisions are negligible at this length and the fold
// layer validates uniqueness via seenGoalIds anyway.
func newGoalID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is exceptional; fall back to a
		// timestamp-derived id so the controller still produces a
		// usable ref.
		return fmt.Sprintf("g_%d", goal.NowMillis())
	}
	return "g_" + hex.EncodeToString(b[:])
}
