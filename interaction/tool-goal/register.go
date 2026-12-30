package toolgoal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/agent"
	"go-harness/core/goal"
	"go-harness/core/session"
	sessionproj "go-harness/core/session-projection"
	"go-harness/core/system-prompt"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// Plugin registers the three goal tools + the system-prompt section
// (Phase 3b-δ-2). The plugin reads from sessionProjection + sessions
// + goalRuntime + agents; the system-prompt section uses the system-
// prompt plugin's Section API directly (this is the only place
// tool-goal imports system-prompt — the layered dependency is
// acceptable because the tool runs in the host composition).
func init() { loader.Register("tool-goal", Plugin()) }

func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "tool-goal",
		Inject: []string{"agents", "goalRuntime", "sessionProjections", "sessions", "tools", "systemPrompt"},
		Apply: func(ctx *cordis.Context, _ any) error {
			reg, _ := cordis.GetAs[*agent.AgentRegistry](ctx, "agents")
			rt, _ := cordis.GetAs[*goal.Runtime](ctx, "goalRuntime")
			proj, _ := cordis.GetAs[*sessionproj.SessionProjectionRegistry](ctx, "sessionProjections")
			store, _ := cordis.GetAs[*session.Store](ctx, "sessions")
			toolrt, _ := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
			sysp, _ := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if toolrt == nil {
				return fmt.Errorf("tool-goal: tools runtime missing")
			}
			if sysp == nil {
				return fmt.Errorf("tool-goal: systemPrompt missing")
			}
			t := &toolset{
				agents:      reg,
				runtime:     rt,
				projections: proj,
				sessions:    store,
			}
			t.register(ctx, toolrt, sysp)
			return nil
		},
	}
}

// toolset holds the dependencies the three goal tools share.
type toolset struct {
	agents      *agent.AgentRegistry
	runtime     *goal.Runtime
	projections *sessionproj.SessionProjectionRegistry
	sessions    *session.Store
}

// register wires the three tools + the policy section.
func (t *toolset) register(ctx *cordis.Context, toolrt *tools.ToolRuntime, sysp *systemprompt.SystemPrompt) {
	_, _ = sysp.Section("tool:goal", GuidanceText(DefaultBlockedAfterConsecutiveRounds))

	_, _ = toolrt.Register(&tools.ToolDefinition{
		Name:        "get_goal",
		Description: getGoalDescription,
		Parameters:  GetGoalParams(),
		Execute: func(_ context.Context, _ losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			a := t.resolveAgent(rc.AgentID)
			if a == nil {
				return nil, fmt.Errorf("tool-goal: agent %s not live", rc.AgentID)
			}
			view := t.currentView(a.Session())
			return GoalValue(view), nil
		},
		Render: RenderGoal,
	})

	_, _ = toolrt.Register(&tools.ToolDefinition{
		Name:        "create_goal",
		Description: createGoalDescription,
		Parameters:  CreateGoalParams(),
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			a := t.resolveAgent(rc.AgentID)
			if a == nil {
				return nil, fmt.Errorf("tool-goal: agent %s not live", rc.AgentID)
			}
			if err := requireDirectHuman(rc); err != nil {
				return nil, err
			}
			rec, _ := args.(map[string]any)
			objective, _ := rec["objective"].(string)
			max, _ := losslessjson.Int(rec["max_goal_rounds"])
			view, err := t.create(a, goal.CreateGoalRequest{
				Objective:     objective,
				MaxGoalRounds: max,
			})
			if err != nil {
				return nil, err
			}
			return GoalValue(view), nil
		},
		Render: RenderGoal,
	})

	_, _ = toolrt.Register(&tools.ToolDefinition{
		Name:        "update_goal",
		Description: updateGoalDescription,
		Parameters:  UpdateGoalParams(),
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			a := t.resolveAgent(rc.AgentID)
			if a == nil {
				return nil, fmt.Errorf("tool-goal: agent %s not live", rc.AgentID)
			}
			rec, _ := args.(map[string]any)
			goalID, _ := rec["goal_id"].(string)
			revision, _ := losslessjson.Int(rec["revision"])
			action, _ := rec["action"].(string)
			if goalID == "" || revision <= 0 {
				return nil, fmt.Errorf("tool-goal: invalid goal_id/revision")
			}
			ref := goal.GoalRef{ID: goal.GoalId(goalID), Revision: revision}
			switch action {
			case "edit":
				if err := requireDirectHuman(rc); err != nil {
					return nil, err
				}
				var req goal.EditGoalRequest
				if obj, ok := rec["objective"].(string); ok && obj != "" {
					req.Objective = &obj
				}
				if cap, ok := losslessjson.Int(rec["max_goal_rounds"]); ok && cap > 0 {
					c := cap
					req.MaxGoalRounds = &c
				}
				view, err := t.edit(a, ref, req)
				return GoalValue(view), err
			case "pause":
				if err := requireDirectHuman(rc); err != nil {
					return nil, err
				}
				view, err := t.transition(a, ref, goal.GoalOpPause, goal.GoalPhasePaused, goal.GoalBlockReason{})
				return GoalValue(view), err
			case "resume":
				if err := requireDirectHuman(rc); err != nil {
					return nil, err
				}
				view, err := t.transition(a, ref, goal.GoalOpResume, goal.GoalPhaseActive, goal.GoalBlockReason{})
				return GoalValue(view), err
			case "complete":
				if err := requireDirectHuman(rc); err != nil {
					return nil, err
				}
				view, err := t.transition(a, ref, goal.GoalOpComplete, goal.GoalPhaseComplete, goal.GoalBlockReason{})
				return GoalValue(view), err
			case "blocked":
				if err := requireDirectHuman(rc); err != nil {
					return nil, err
				}
				reason, _ := rec["blocked_reason"].(string)
				if strings.TrimSpace(reason) == "" {
					return nil, fmt.Errorf("tool-goal: blocked_reason required for action=blocked")
				}
				view, err := t.transition(a, ref, goal.GoalOpBlock, goal.GoalPhaseBlocked, goal.GoalBlockReason{
					Code:    "model-reported",
					Message: reason,
				})
				return GoalValue(view), err
			}
			return nil, fmt.Errorf("tool-goal: unknown action %q", action)
		},
		Render: RenderGoal,
	})
}

// resolveAgent looks up the live agent for the tool call's
// RunContext-supplied AgentID. Returns nil when the agent is absent.
func (t *toolset) resolveAgent(agentID string) agent.Agent {
	if t.agents == nil {
		return nil
	}
	a, _ := t.agents.Get(agentID)
	return a
}

// currentView reads the goal projection cell for one session,
// layering the runtime activation onto a GoalView.
func (t *toolset) currentView(sess *session.Session) *goal.GoalView {
	projection, ok := t.foldProjection(sess)
	if !ok {
		return nil
	}
	activation := goal.ActivationDisarmed
	if t.runtime != nil {
		activation = t.runtime.Get(sess.ID()).Activation
	}
	return &goal.GoalView{
		Snapshot:      projection.Goal,
		RoundsStarted: projection.RoundsStarted,
		CreatedAt:     projection.CreatedAt,
		UpdatedAt:     projection.UpdatedAt,
		Activation:    activation,
	}
}

// foldProjection reads the goal projection cell from the registry.
// Falls back to walking the session log when the registry is absent.
func (t *toolset) foldProjection(sess *session.Session) (goal.GoalProjection, bool) {
	if t.projections != nil {
		snap := t.projections.Snapshot(sess, []string{goal.ProjectionKey})
		if raw, ok := snap.Values[goal.ProjectionKey]; ok {
			if v, ok := raw.(goal.GoalProjection); ok {
				return v, true
			}
		}
		return goal.GoalProjection{}, false
	}
	var st goal.GoalProjectionState
	for _, ev := range sess.Events() {
		st = goal.Apply(st, ev)
		if st.Failure != "" {
			return goal.GoalProjection{}, false
		}
	}
	if st.Current == nil {
		return goal.GoalProjection{}, false
	}
	return *st.Current, true
}

// requireDirectHuman is the v1 authority check: every tool call
// requires a non-empty agent context. The full turn-level user-
// source check (dsh requireDirectHuman — scan recent turns for a
// user-sourced message) lands in δ-3 when RunContext exposes turn
// history.
func requireDirectHuman(rc tools.RunContext) error {
	if rc.AgentID == "" {
		return fmt.Errorf("tool-goal: missing agent context (requireDirectHuman)")
	}
	return nil
}

// create / edit / transition helpers. Each validates CAS via
// ApplySnapshotChange before appending the event.
func (t *toolset) create(a agent.Agent, req goal.CreateGoalRequest) (*goal.GoalView, error) {
	sess := a.Session()
	prevState := foldAllGoal(sess)
	if prevState.Current != nil {
		return nil, goal.NewGoalError(goal.GoalErrInconsistent,
			"tool-goal: a current goal already exists", nil)
	}
	if req.MaxGoalRounds == 0 {
		req.MaxGoalRounds = goal.DefaultMaxGoalRounds
	} else if req.MaxGoalRounds < 0 {
		return nil, goal.NewGoalError(goal.GoalErrRoundCapInvalid,
			fmt.Sprintf("maxGoalRounds=%d must be positive", req.MaxGoalRounds), nil)
	}
	now := goal.NowMillis()
	id := freshGoalID()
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
	if _, err := goal.ApplySnapshotChange(prevState, meta); err != nil {
		return nil, err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	if t.runtime != nil {
		t.runtime.Set(sess.ID(), goal.ActivationArmed)
	}
	view := &goal.GoalView{
		Snapshot:      meta.Goal,
		RoundsStarted: 0,
		CreatedAt:     now,
		UpdatedAt:     now,
		Activation:    goal.ActivationArmed,
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: meta.Operation,
		Ref:       meta.Goal.Ref,
		Goal:      view,
	})
	return view, nil
}

func (t *toolset) edit(a agent.Agent, ref goal.GoalRef, req goal.EditGoalRequest) (*goal.GoalView, error) {
	sess := a.Session()
	prevState := foldAllGoal(sess)
	if prevState.Current == nil {
		return nil, goal.NewGoalError(goal.GoalErrMissingGoal,
			"tool-goal: edit requires a current goal", nil)
	}
	if prevState.Current.Goal.Ref.ID != ref.ID || prevState.Current.Goal.Ref.Revision != ref.Revision {
		return nil, goal.NewGoalError(goal.GoalErrStaleRevision,
			fmt.Sprintf("tool-goal: stale ref %s/%d vs %s/%d",
				ref.ID, ref.Revision,
				prevState.Current.Goal.Ref.ID, prevState.Current.Goal.Ref.Revision), nil)
	}
	if !req.HasAny() {
		return nil, goal.NewGoalError(goal.GoalErrEditEmpty,
			"tool-goal: edit requires objective or max_goal_rounds", nil)
	}
	newObjective := prevState.Current.Goal.Objective
	if req.Objective != nil {
		newObjective = *req.Objective
	}
	newMax := prevState.Current.Goal.MaxGoalRounds
	if req.MaxGoalRounds != nil {
		newMax = *req.MaxGoalRounds
	}
	if newObjective == "" {
		return nil, goal.NewGoalError(goal.GoalErrEmptyObjective,
			"tool-goal: edit cannot leave objective empty", nil)
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: goal.GoalOpEdit,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: ref.ID, Revision: ref.Revision + 1},
			Objective:     newObjective,
			Phase:         prevState.Current.Goal.Phase,
			BlockedReason: prevState.Current.Goal.BlockedReason,
			MaxGoalRounds: newMax,
		},
		RoundsStarted: prevState.Current.RoundsStarted,
		CreatedAt:     prevState.Current.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prevState, meta); err != nil {
		return nil, err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	view := &goal.GoalView{
		Snapshot:      meta.Goal,
		RoundsStarted: meta.RoundsStarted,
		CreatedAt:     meta.CreatedAt,
		UpdatedAt:     meta.UpdatedAt,
		Activation:    goal.ActivationArmed,
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: meta.Operation,
		Ref:       meta.Goal.Ref,
		Goal:      view,
	})
	return view, nil
}

func (t *toolset) transition(a agent.Agent, ref goal.GoalRef, op goal.GoalOperation, next goal.GoalPhase, reason goal.GoalBlockReason) (*goal.GoalView, error) {
	sess := a.Session()
	prevState := foldAllGoal(sess)
	if prevState.Current == nil {
		return nil, goal.NewGoalError(goal.GoalErrMissingGoal,
			"tool-goal: transition requires a current goal", nil)
	}
	if prevState.Current.Goal.Ref.ID != ref.ID || prevState.Current.Goal.Ref.Revision != ref.Revision {
		return nil, goal.NewGoalError(goal.GoalErrStaleRevision,
			fmt.Sprintf("tool-goal: stale ref %s/%d vs %s/%d",
				ref.ID, ref.Revision,
				prevState.Current.Goal.Ref.ID, prevState.Current.Goal.Ref.Revision), nil)
	}
	if op == goal.GoalOpResume && prevState.Current.RoundsStarted >= prevState.Current.Goal.MaxGoalRounds {
		return nil, goal.NewGoalError(goal.GoalErrRoundExhausted,
			fmt.Sprintf("roundsStarted=%d reached maxGoalRounds=%d",
				prevState.Current.RoundsStarted, prevState.Current.Goal.MaxGoalRounds), nil)
	}
	var blocked *goal.GoalBlockReason
	if next == goal.GoalPhaseBlocked && reason.Code != "" {
		blocked = &reason
	}
	now := goal.NowMillis()
	meta := &goal.SnapshotChangeMeta{
		Kind:      goal.SessionEventType,
		Version:   goal.SessionEventVersion,
		Operation: op,
		Goal: goal.GoalSnapshot{
			Ref:           goal.GoalRef{ID: ref.ID, Revision: ref.Revision + 1},
			Objective:     prevState.Current.Goal.Objective,
			Phase:         next,
			BlockedReason: blocked,
			MaxGoalRounds: prevState.Current.Goal.MaxGoalRounds,
		},
		RoundsStarted: prevState.Current.RoundsStarted,
		CreatedAt:     prevState.Current.CreatedAt,
		UpdatedAt:     now,
	}
	if _, err := goal.ApplySnapshotChange(prevState, meta); err != nil {
		return nil, err
	}
	sess.Append(goal.SessionEventType, goal.EncodeSnapshotChange(meta))
	if t.runtime != nil {
		if op == goal.GoalOpResume {
			t.runtime.Set(sess.ID(), goal.ActivationArmed)
		} else {
			t.runtime.Set(sess.ID(), goal.ActivationDisarmed)
		}
	}
	activation := goal.ActivationDisarmed
	if op == goal.GoalOpResume {
		activation = goal.ActivationArmed
	}
	view := &goal.GoalView{
		Snapshot:      meta.Goal,
		RoundsStarted: meta.RoundsStarted,
		CreatedAt:     meta.CreatedAt,
		UpdatedAt:     meta.UpdatedAt,
		Activation:    activation,
	}
	goal.EmitGoalChanged(a, goal.GoalChangedPayload{
		SessionID: sess.ID(),
		Operation: meta.Operation,
		Ref:       meta.Goal.Ref,
		Goal:      view,
	})
	return view, nil
}

// foldAllGoal walks the session log and returns the projection state.
func foldAllGoal(sess *session.Session) goal.GoalProjectionState {
	var state goal.GoalProjectionState
	for _, ev := range sess.Events() {
		state = goal.Apply(state, ev)
		if state.Failure != "" {
			return state
		}
	}
	return state
}

// freshGoalID returns a fresh "g_<16hex>" id.
func freshGoalID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("g_%d", goal.NowMillis())
	}
	return "g_" + hex.EncodeToString(b[:])
}

// toInt reads any numeric shape the wire layer can produce. Delegates
// to losslessjson.Int which already handles json.Number (the shape
// losslessjson.Unmarshal produces), int, int64, and integral float64.
// The earlier local switch missed json.Number and silently mapped any
// losslessjson-decoded number to 0 — which made update_goal's
// revision check fire as "invalid goal_id/revision" the moment any
// LLM hit the tool.
func toInt(v any) (int, bool) { return losslessjson.Int(v) }

// keep llm import live while we only use it transitively through
// tool definitions.
var _ llm.ContentBlock
