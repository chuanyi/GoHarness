package goalrounddriver

import (
	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/llm/llm"
)

// registerListeners installs the 8+ event listeners the dsh driver
// uses (cordis On with scope filter on the agent subtree where
// applicable). Each listener consults d.requestDrive / d.disarm /
// state mutations; the listeners do NOT call any goal mutation
// directly — writePause / writeBlock handle the session-log writes.
//
// All EmitScoped agent events use Global:true (memory
// go-harness-agent-status-push-2026-09 — EmitScoped events only reach
// non-scoped listeners when Global is set).
func registerListeners(d *Driver, ctx *cordis.Context) {
	// agent/error → disarm the failing agent's goal.
	_, _ = cordis.OnWithOptions(ctx, agent.AgentError,
		cordis.ListenerOptions{Global: true},
		func(p agent.ErrorPayload) {
			a := lookupAgent(d, p.AgentID)
			if a == nil {
				return
			}
			st := d.states.Get(a.Session().ID())
			if st != nil {
				d.disarm(st)
			}
		},
	)

	// agent/created → install state.
	_, _ = cordis.OnWithOptions(ctx, agent.AgentCreated,
		cordis.ListenerOptions{Global: true},
		func(p agent.CreatedPayload) {
			d.states.GetOrCreate(p.SessionID, p.Agent)
		},
	)

	// agent/disposed → drop state + cancel worker.
	_, _ = cordis.OnWithOptions(ctx, agent.AgentDisposed,
		cordis.ListenerOptions{Global: true},
		func(p agent.DisposedPayload) {
			d.states.Drop(p.AgentID)
			d.runMu.Lock()
			delete(d.runs, p.AgentID)
			d.runMu.Unlock()
		},
	)

	// agent/pre-step → the reservation fence. Validates the goal-round
	// message's identity against the live state; rejects on mismatch
	// (restoreClaimed automatically puts non-goal claimed messages
	// back into the inbox — phase 3b-α-2).
	_, _ = cordis.OnWaterfall(ctx, agent.PreStepEvent,
		func(req *agent.PreStepRequest, next func() (any, error)) (any, error) {
			msg, source, ok := agentGoalRoundMessage(req.Messages)
			if !ok {
				return next()
			}
			st := d.states.Get(req.Agent.Session().ID())
			view := d.currentGoal(req.Agent.Session())
			if !validReservation(st, view, msg.Content, source) {
				if st != nil {
					st.MarkCancelled(msg.ID)
					st.Attempt = nil
				}
				d.requestDrive(req.Agent.Session().ID())
				return nil, &listenerErr{"goal-round-driver: reservation rejected"}
			}
			if st != nil {
				st.MarkClaimed(msg.ID)
			}
			return next()
		},
	)

	// agent/status (idle) → cancel a canceled attempt + redrive.
	_, _ = cordis.OnWithOptions(ctx, agent.AgentStatus,
		cordis.ListenerOptions{Global: true},
		func(p agent.StatusPayload) {
			if p.Status != "idle" {
				return
			}
			a := lookupAgent(d, p.AgentID)
			if a == nil {
				return
			}
			st := d.states.GetOrCreate(p.AgentID, a)
			st.CompetingQueued = false
			if st.Attempt != nil && st.Attempt.Cancelled { //nolint:misspell
				view := d.currentGoal(a.Session())
				if view != nil && view.Snapshot.Phase == goal.GoalPhaseActive &&
					view.Activation == goal.ActivationArmed {
					_ = writePause(a.Session(), d.runtime, view.Snapshot.Ref)
				}
				st.Attempt = nil
			}
			d.requestDrive(p.AgentID)
		},
	)

	// goal/changed → set durability checkpoint + redrive (dsh
	// packages/goal/goal-round-driver/src/index.ts:278). Every goal
	// mutation (command-goal / tool-goal / goal-controller RPCs /
	// driver writePause / writeBlock) emits this on the agent's cordis
	// subtree after the goal/change event lands. Without this listener
	// the driver has no trigger to wake up when the user runs /goal
	// — the goal projection updates but the driver never calls
	// drive() and no Followup is enqueued. Matches dsh
	// `state.needsCheckpoint = true; requestDrive(state)`.
	_, _ = cordis.OnWithOptions(ctx, goal.GoalChangedEvent,
		cordis.ListenerOptions{Global: true},
		func(p goal.GoalChangedPayload) {
			a := lookupAgent(d, p.SessionID)
			if a == nil {
				return
			}
			st := d.states.GetOrCreate(p.SessionID, a)
			st.NeedsCheckpoint = true
			d.requestDrive(p.SessionID)
		},
	)

	// agent/inbox/inserted → competing prompt detection.
	_, _ = cordis.OnWithOptions(ctx, agent.AgentInboxInserted,
		cordis.ListenerOptions{Global: true},
		func(p agent.InboxInsertedPayload) {
			if _, isOurs := extractGoalMessageSource(p.Message.Source); isOurs {
				return
			}
			st := d.states.Get(p.AgentID)
			if st == nil {
				return
			}
			st.CompetingQueued = true
			if st.Attempt != nil && st.Attempt.Phase == PhaseQueued {
				st.Attempt.Stale = true
			}
		},
	)

	// agent/inbox/claimed → mark the attempt claimed.
	_, _ = cordis.OnWithOptions(ctx, agent.AgentInboxClaimed,
		cordis.ListenerOptions{Global: true},
		func(p agent.InboxClaimedPayload) {
			st := d.states.Get(p.AgentID)
			if st == nil {
				return
			}
			for _, m := range p.Messages {
				if _, ok := extractGoalMessageSource(m.Source); ok {
					st.MarkClaimed(m.ID)
				}
			}
		},
	)

	// agent/inbox/discarded → mark canceled + redrive.
	_, _ = cordis.OnWithOptions(ctx, agent.AgentInboxDiscarded,
		cordis.ListenerOptions{Global: true},
		func(p agent.InboxDiscardedPayload) {
			st := d.states.Get(p.AgentID)
			if st == nil {
				return
			}
			st.MarkCancelled(p.Message.ID)
			d.requestDrive(p.AgentID)
		},
	)
}

// lookupAgent resolves a live agent by session id. Returns nil if the
// agent is no longer registered (disposed mid-event). The driver
// treats nil-agent listeners as no-ops.
func lookupAgent(d *Driver, agentID string) agent.Agent {
	a, ok := d.agents.Get(agentID)
	if !ok {
		return nil
	}
	return a
}

// _ keeps imports alive while γ-2 stabilizes.
var _ = llm.RoleUser
