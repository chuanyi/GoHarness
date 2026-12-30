// Package commandgoal registers the /goal slash command — the user-
// side runtime switch for the same-session long-running objective
// tracker (companion to the model-facing tool-goal tools). The slash
// form here matches dsh /goal: <objective> | clear | edit <objective>
// | pause | resume | (bare invocation reads the current state).
//
// Wire path (frontend → backend):
//
//	GoalBar.onAction / `/goal` typed into the composer
//	  → session.command(`/goal <args>`)
//	    → commands.execute({sessionId, line})
//	      → typert session-controller/handleCommandsExecute
//	        → commands.Runtime.Execute(sess, line)
//	          → this handler
//	            → goal-runtime mutation (write goal/change event)
//	            → returns a one-line text reply
//
// Mutation semantics match the wire controller's `goals/*` RPCs
// (core/goal/mutators.go); the command package writes the same
// goal/change events directly so it does not depend on the host
// controller layer.
package commandgoal

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	"go-harness/interaction/commands"
)

// PluginName is the cordis plugin name.
const PluginName = "command-goal"

// Plugin wires the /goal command into the commands runtime.
func init() { loader.Register("command-goal", Plugin()) }

func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"commands", "agents", "goalRuntime"},
		Apply:  apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	rt, ok := cordis.GetAs[*commands.Runtime](ctx, commands.ServiceName)
	if !ok {
		return fmt.Errorf("%s: commands service missing", PluginName)
	}
	agents, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
	runtime, _ := cordis.GetAs[*goal.Runtime](ctx, "goalRuntime")
	svc := &service{agents: agents, runtime: runtime}
	_, err := rt.Register(commands.CommandDefinition{
		Name:        "goal",
		Description: "set or view the goal for a long-running task",
		Input: &commands.CommandInputDescriptor{
			Hint: "[<objective>|clear|edit <objective>|pause|resume]",
		},
		Handler: func(inv commands.CommandInvocation) (commands.CommandResult, error) {
			return svc.execute(inv)
		},
	})
	return err
}

// service holds the dependencies the /goal handler needs.
type service struct {
	agents  *agent.AgentRegistry
	runtime *goal.Runtime
}

// execute runs the parsed subcommand against the agent's session.
// Errors are returned to the commands runtime as the standard
// CommandResult shape.
func (s *service) execute(inv commands.CommandInvocation) (commands.CommandResult, error) {
	a := s.resolveAgent(inv.SessionID)
	if a == nil {
		return commands.CommandResult{}, fmt.Errorf("/goal: agent %s not live", inv.SessionID)
	}
	line := strings.TrimSpace(inv.RawInput)
	if line == "" {
		return s.view(a)
	}
	switch {
	case line == "clear":
		return s.clear(a)
	case line == "pause":
		return s.pause(a)
	case line == "resume":
		return s.resume(a)
	case strings.HasPrefix(line, "edit "):
		return s.edit(a, strings.TrimSpace(strings.TrimPrefix(line, "edit ")))
	default:
		return s.create(a, line)
	}
}

func (s *service) resolveAgent(agentID string) agent.Agent {
	if s.agents == nil {
		return nil
	}
	a, _ := s.agents.Get(agentID)
	return a
}

// view returns the current goal state as a one-line summary.
func (s *service) view(a agent.Agent) (commands.CommandResult, error) {
	sess := a.Session()
	prev := foldAllGoalCmd(sess)
	if prev.Current == nil {
		return commands.CommandResult{Text: "no current goal"}, nil
	}
	v := prev.Current
	act := goal.ActivationDisarmed
	if s.runtime != nil {
		act = s.runtime.Get(sess.ID()).Activation
	}
	return commands.CommandResult{
		Text: fmt.Sprintf("goal %s/%d %s: %s (rounds %d/%d, %s)",
			v.Goal.Ref.ID, v.Goal.Ref.Revision,
			string(v.Goal.Phase), v.Goal.Objective,
			v.RoundsStarted, v.Goal.MaxGoalRounds, string(act)),
	}, nil
}

// create starts a new goal.
func (s *service) create(a agent.Agent, objective string) (commands.CommandResult, error) {
	sess := a.Session()
	prev := foldAllGoalCmd(sess)
	// A complete current goal is REPLACED (dsh parity:
	// packages/goal/command-goal/src/index.ts:143-153 — `current.phase !== 'complete'`
	// is the only blocker). The model-facing update_goal complete workflow
	// naturally drives goals into the complete phase, after which the
	// user-facing /goal command must be able to start a new objective
	// without forcing a /goal clear round-trip. ui-goal only paints the
	// bar when phase=active+armed, so a complete current goal is
	// invisible to the user — erroring "already exists" on it would be
	// a confusing foot-gun.
	if prev.Current != nil && prev.Current.Goal.Phase != goal.GoalPhaseComplete {
		return commands.CommandResult{}, fmt.Errorf(
			"/goal: a goal is already %s (%s/%d); use /goal edit <objective> or /goal clear first",
			string(prev.Current.Goal.Phase),
			prev.Current.Goal.Ref.ID, prev.Current.Goal.Ref.Revision)
	}
	id := freshGoalIDCmd()
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpCreate,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: goal.GoalId(id), Revision: 1},
			Objective:     objective,
			Phase:         goal.GoalPhaseActive,
			MaxGoalRounds: goal.DefaultMaxGoalRounds,
		},
		RoundsStarted: 0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prev, meta); err != nil {
		return commands.CommandResult{}, err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	if s.runtime != nil {
		s.runtime.Set(sess.ID(), goal.ActivationArmed)
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: sess.ID(),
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
	return commands.CommandResult{
		Text: fmt.Sprintf("goal %s created", id),
	}, nil
}

// edit replaces the objective on the current goal.
func (s *service) edit(a agent.Agent, objective string) (commands.CommandResult, error) {
	sess := a.Session()
	prev := foldAllGoalCmd(sess)
	if prev.Current == nil {
		return commands.CommandResult{}, fmt.Errorf("/goal edit: no current goal")
	}
	if objective == "" {
		return commands.CommandResult{}, fmt.Errorf("/goal edit: new objective must be non-empty")
	}
	// Edit on a complete goal BECOMES a fresh create (dsh parity:
	// packages/goal/command-goal/src/index.ts:154-160 — `if (current.phase
	// === 'complete')` short-circuits to the create branch). The fold
	// would otherwise reject edit with GOAL_INVALID_PHASE because edit
	// requires prev phase == next phase, and there's no "next" non-complete
	// phase we can move to. Reusing create keeps the user-facing grammar
	// (`/goal edit <text>` works the same whether or not the prior goal
	// is still active) and lands a fresh ID at revision 1.
	if prev.Current.Goal.Phase == goal.GoalPhaseComplete {
		return s.create(a, objective)
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpEdit,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: prev.Current.Goal.Ref.ID, Revision: prev.Current.Goal.Ref.Revision + 1},
			Objective:     objective,
			Phase:         prev.Current.Goal.Phase,
			BlockedReason: prev.Current.Goal.BlockedReason,
			MaxGoalRounds: prev.Current.Goal.MaxGoalRounds,
		},
		RoundsStarted: prev.Current.RoundsStarted,
		CreatedAt:     prev.Current.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prev, meta); err != nil {
		return commands.CommandResult{}, err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	// Edit keeps the activation state — armed stays armed, disarmed
	// stays disarmed (dsh edit is silent on activation). Read the
	// current activation before emitting so the payload reflects what
	// the projection cell will look like after the listener runs.
	var act = goal.ActivationDisarmed
	if s.runtime != nil {
		act = s.runtime.Get(sess.ID()).Activation
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: sess.ID(),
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
	return commands.CommandResult{
		Text: fmt.Sprintf("goal %s/%d edited", prev.Current.Goal.Ref.ID, prev.Current.Goal.Ref.Revision+1),
	}, nil
}

func (s *service) pause(a agent.Agent) (commands.CommandResult, error) {
	return s.phaseTransition(a, goal.GoalOpPause, goal.GoalPhasePaused, "paused")
}

func (s *service) resume(a agent.Agent) (commands.CommandResult, error) {
	return s.phaseTransition(a, goal.GoalOpResume, goal.GoalPhaseActive, "resumed")
}

func (s *service) clear(a agent.Agent) (commands.CommandResult, error) {
	sess := a.Session()
	prev := foldAllGoalCmd(sess)
	if prev.Current == nil {
		return commands.CommandResult{}, fmt.Errorf("/goal clear: no current goal")
	}
	now := goal.NowMillis()
	meta := &goal.ClearChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpClear,
		Cleared: goal.GoalRef{
			ID:       prev.Current.Goal.Ref.ID,
			Revision: prev.Current.Goal.Ref.Revision + 1,
		},
		ClearedAt: now,
	}
	if _, err := goal.ApplyClearChange(prev, meta); err != nil {
		return commands.CommandResult{}, err
	}
	sess.Append(goal.SessionEventType, goal.EncodeClearChange(meta))
	if s.runtime != nil {
		s.runtime.Set(sess.ID(), goal.ActivationDisarmed)
	}
	// Clear is a tombstone — Goal is nil (matches dsh cleared-payload
	// semantics; the driver sees view==nil and returns from drive()).
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: meta.Operation,
		Ref:       meta.Cleared,
		Goal:      nil,
	})
	return commands.CommandResult{Text: "goal cleared"}, nil
}

func (s *service) phaseTransition(a agent.Agent, op goal.GoalOperation, next goal.GoalPhase, label string) (commands.CommandResult, error) {
	sess := a.Session()
	prev := foldAllGoalCmd(sess)
	if prev.Current == nil {
		return commands.CommandResult{}, fmt.Errorf("/goal %s: no current goal", label)
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: op,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: prev.Current.Goal.Ref.ID, Revision: prev.Current.Goal.Ref.Revision + 1},
			Objective:     prev.Current.Goal.Objective,
			Phase:         next,
			MaxGoalRounds: prev.Current.Goal.MaxGoalRounds,
		},
		RoundsStarted: prev.Current.RoundsStarted,
		CreatedAt:     prev.Current.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prev, meta); err != nil {
		return commands.CommandResult{}, err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	var act goal.GoalActivation
	if op == goal.GoalOpResume {
		act = goal.ActivationArmed
	} else {
		act = goal.ActivationDisarmed
	}
	if s.runtime != nil {
		s.runtime.Set(sess.ID(), act)
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: sess.ID(),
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
	return commands.CommandResult{
		Text: fmt.Sprintf("goal %s", label),
	}, nil
}

// activation renders the current activation for view().
// foldAllGoalCmd walks the session log and returns the projection
// state (mirror of driver/foldAll).
func foldAllGoalCmd(sess *session.Session) goal.GoalProjectionState {
	var st goal.GoalProjectionState
	for _, ev := range sess.Events() {
		st = goal.Apply(st, ev)
		if st.Failure != "" {
			return st
		}
	}
	return st
}

// freshGoalIDCmd mints a "g_<16hex>" id.
func freshGoalIDCmd() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("g_%d", goal.NowMillis())
	}
	return "g_" + hex.EncodeToString(b[:])
}
