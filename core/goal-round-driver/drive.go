package goalrounddriver

import (
	"fmt"
	"sync"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/llm/llm"
)

// Driver is the runtime instance of the goal-round-driver (dsh
// DriverState's parent). It holds the per-process state map, the
// shared dependencies, and the per-agent goroutine that coalesces
// requestDrive calls.
type Driver struct {
	ctx         *cordis.Context
	states      *StateMap
	runtime     *goal.Runtime
	projections *sessionproj.SessionProjectionRegistry
	agents      *agent.AgentRegistry
	sessions    *session.Store

	// runMu serializes per-agent drive workers; one goroutine at a
	// time per agent.
	runMu sync.Mutex
	runs  map[string]chan struct{}
}

// NewDriver constructs the runtime. Plugin.Apply calls this once.
func NewDriver(
	ctx *cordis.Context,
	states *StateMap,
	runtime *goal.Runtime,
	projections *sessionproj.SessionProjectionRegistry,
	agents *agent.AgentRegistry,
	sessions *session.Store,
) *Driver {
	return &Driver{
		ctx:         ctx,
		states:      states,
		runtime:     runtime,
		projections: projections,
		agents:      agents,
		sessions:    sessions,
		runs:        map[string]chan struct{}{},
	}
}

// currentGoal reads the goal projection cell. Returns nil when no
// goal is current or the registry is absent.
func (d *Driver) currentGoal(sess *session.Session) *goal.GoalView {
	if d.projections == nil {
		return nil
	}
	snap := d.projections.Snapshot(sess, []string{goal.ProjectionKey})
	raw, ok := snap.Values[goal.ProjectionKey]
	if !ok || raw == nil {
		return nil
	}
	v, ok := raw.(goal.GoalProjection)
	if !ok {
		return nil
	}
	return viewFromProjection(&v, d.runtime.Get(sess.ID()).Activation)
}

// viewFromProjection layers the process-local activation onto the
// projection view (dsh goal view derivation).
func viewFromProjection(p *goal.GoalProjection, activation goal.GoalActivation) *goal.GoalView {
	return &goal.GoalView{
		Snapshot:      p.Goal,
		RoundsStarted: p.RoundsStarted,
		CreatedAt:     p.CreatedAt,
		UpdatedAt:     p.UpdatedAt,
		Activation:    activation,
	}
}

// readyToDrive reports whether this exact agent is quiescent with no
// competing prompt and the fiber is live.
func (d *Driver) readyToDrive(st *DriverState) bool {
	if st.Stopping {
		return false
	}
	if st.Agent == nil {
		return false
	}
	if live, ok := d.agents.Get(st.Agent.Session().ID()); !ok || live != st.Agent {
		return false
	}
	if st.Agent.Status() != "idle" {
		return false
	}
	if st.CompetingQueued {
		return false
	}
	return true
}

// readyAfterCheckpoint re-evaluates readyToDrive AND the
// needsCheckpoint flag — a flush may have arrived in the meantime.
func (d *Driver) readyAfterCheckpoint(st *DriverState) bool {
	return d.readyToDrive(st) && !st.NeedsCheckpoint
}

// disarm marks the runtime activation disarmed if the goal is current.
// Failures are logged and ignored (the driver is best-effort here).
func (d *Driver) disarm(st *DriverState) {
	view := d.currentGoal(st.Agent.Session())
	if view == nil {
		return
	}
	if view.Activation == goal.ActivationDisarmed {
		return
	}
	d.runtime.Set(st.Agent.Session().ID(), goal.ActivationDisarmed)
}

// drive is the per-agent worker body. Called by requestDrive on a
// goroutine; returns when no further triggers are pending.
func (d *Driver) drive(st *DriverState) {
	if !d.readyToDrive(st) {
		return
	}

	if st.NeedsCheckpoint {
		// γ-2 milestone: phase 3b-γ-3 wires the actual session.flush
		// via the persistence service; until then the flag clears so
		// the drive loop doesn't loop on it. The next goal/change
		// event re-sets it.
		st.NeedsCheckpoint = false
		if !d.readyAfterCheckpoint(st) {
			return
		}
	}

	// If an attempt is in flight, this drive pass is its post-claim
	// follow-up (the fence already admitted it; nothing more to do).
	if st.Attempt != nil {
		st.Attempt = nil
		st.NeedsCheckpoint = true
		// dsh parity (state.requested = true): run another pass right
		// away so the next round is reserved without waiting for an
		// outside trigger — otherwise the goal stalls after one round.
		st.Requested = true
		return
	}

	view := d.currentGoal(st.Agent.Session())
	if view == nil ||
		view.Snapshot.Phase != goal.GoalPhaseActive ||
		view.Activation != goal.ActivationArmed {
		return
	}
	if view.RoundsStarted >= view.Snapshot.MaxGoalRounds {
		// Round budget cap. Block the goal with a stable code.
		_ = writeBlock(st.Agent.Session(), d.runtime, view.Snapshot.Ref, goal.GoalBlockReason{
			Code:    goal.BlockedCodeRoundLimit,
			Message: fmt.Sprintf("Goal reached its configured limit of %d rounds.", view.Snapshot.MaxGoalRounds),
		})
		return
	}

	// Queue a new round.
	nextRound := view.RoundsStarted + 1
	content := renderGoalRoundPrompt(*view, nextRound)
	msg := newGoalRoundMessage(view.Snapshot.Ref, nextRound, content)
	reservation := &RoundAttempt{
		RoundIdentity: RoundIdentity{
			GoalID:   view.Snapshot.Ref.ID,
			Revision: view.Snapshot.Ref.Revision,
			Round:    nextRound,
		},
		MessageID: msg.ID,
		Content:   content,
		Phase:     PhaseQueued,
	}
	st.MarkQueued(reservation)
	if err := st.Agent.Followup(msg); err != nil {
		st.Attempt = nil
		d.ctx.Logger().Warn("goal-round-driver: followup failed",
			"agent", st.Agent.Session().ID(), "round", nextRound, "error", err)
		view := d.currentGoal(st.Agent.Session())
		if view != nil && view.Snapshot.Ref.ID == reservation.GoalID &&
			view.Snapshot.Ref.Revision == reservation.Revision &&
			view.Snapshot.Phase == goal.GoalPhaseActive &&
			view.Activation == goal.ActivationArmed {
			_ = writeBlock(st.Agent.Session(), d.runtime, view.Snapshot.Ref, goal.GoalBlockReason{
				Code:    "queue-failed",
				Message: fmt.Sprintf("Could not queue goal round %d: %s", nextRound, err.Error()),
			})
		}
	}
}

// requestDrive coalesces triggers onto one agent-local serialized
// worker. Multiple triggers within the same drive pass collapse into
// one; a fresh trigger after the worker retires starts another pass.
func (d *Driver) requestDrive(sessionID string) {
	st := d.states.Get(sessionID)
	if st == nil || st.Stopping {
		return
	}
	st.Requested = true

	d.runMu.Lock()
	defer d.runMu.Unlock()
	if _, ok := d.runs[sessionID]; ok {
		// A worker is already running; it'll pick up the Requested
		// flag at the top of its loop.
		return
	}
	run := d.runWorker(sessionID)
	d.runs[sessionID] = run
}

func (d *Driver) runWorker(sessionID string) chan struct{} {
	done := make(chan struct{})
	go func() {
		// Always release the runs entry on worker exit — normal completion,
		// nil-agent stale state, and stopping teardown all funnel through
		// this defer. Without it, requestDrive's "is a worker already
		// running?" check hits a stale entry and returns early, so any
		// future goal/changed (or agent/status idle) trigger for the same
		// session never starts a fresh worker — symptom: the agent goes
		// silent after the first goal round even though the projection
		// still shows a live goal (memory go-harness-goal-runs-leak-2026-09,
		// dsh retire parity at packages/goal/goal-round-driver/src/index.ts:231).
		defer func() {
			d.runMu.Lock()
			delete(d.runs, sessionID)
			d.runMu.Unlock()
			close(done)
		}()
		for {
			d.runMu.Lock()
			st := d.states.Get(sessionID)
			if st == nil || st.Stopping || !st.Requested {
				d.runMu.Unlock()
				return
			}
			st.Requested = false
			d.runMu.Unlock()

			if st.Agent == nil {
				// Stale state — drop the run (defer above still runs).
				return
			}
			d.drive(st)
		}
	}()
	return done
}

// newGoalRoundMessage builds the synthetic user message carrying the
// driver round attribution in Source.Metadata. The pre-step fence
// reads these fields to validate the reservation.
func newGoalRoundMessage(ref goal.GoalRef, round int, content []llm.ContentBlock) llm.Message {
	return llm.Message{
		ID:      llm.MintMessageID(),
		Role:    llm.RoleUser,
		Content: content,
		Source: llm.Source{
			Kind: llm.SourceUser,
			Metadata: map[string]any{
				"goalId":   string(ref.ID),
				"revision": ref.Revision,
				"round":    round,
			},
		},
	}
}
